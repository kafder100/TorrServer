package torr

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/anacrolix/dms/dlna"
	"github.com/anacrolix/missinggo/v2/httptoo"
	"github.com/anacrolix/torrent"

	mt "server/mimetype"
	sets "server/settings"
	"server/torr/state"
)

// Add atomic counter for concurrent streams
var activeStreams int32

// type contextResponseWriter struct {
// 	http.ResponseWriter
// 	ctx context.Context
// }

// func (w *contextResponseWriter) Write(p []byte) (n int, err error) {
// 	// Check context before each write
// 	select {
// 	case <-w.ctx.Done():
// 		return 0, w.ctx.Err()
// 	default:
// 		return w.ResponseWriter.Write(p)
// 	}
// }

func (t *Torrent) Stream(fileID int, req *http.Request, resp http.ResponseWriter) error {
	// Increment active streams counter
	streamID := atomic.AddInt32(&activeStreams, 1)
	defer atomic.AddInt32(&activeStreams, -1)

	if !t.GotInfo() {
		http.NotFound(resp, req)
		return errors.New("torrent doesn't have info yet")
	}
	// Get file information
	st := t.Status()
	var stFile *state.TorrentFileStat
	for _, fileStat := range st.FileStats {
		if fileStat.Id == fileID {
			stFile = fileStat
			break
		}
	}
	// The handler has already checked the request, so every failure from here on must
	// still answer it: returning without a write made gin send an empty 200 OK, which
	// players read as a zero-length file.
	if stFile == nil {
		err := fmt.Errorf("file with id %v not found", fileID)
		http.Error(resp, err.Error(), http.StatusNotFound)
		return err
	}
	// Find the actual torrent file
	files := t.Files()
	var file *torrent.File
	for _, tfile := range files {
		if tfile.Path() == stFile.Path {
			file = tfile
			break
		}
	}
	if file == nil {
		err := fmt.Errorf("file with id %v not found", fileID)
		http.Error(resp, err.Error(), http.StatusNotFound)
		return err
	}
	// Check file size limit
	if int64(sets.MaxSize) > 0 && file.Length() > int64(sets.MaxSize) {
		err := fmt.Errorf("file size exceeded max allowed %d bytes", sets.MaxSize)
		log.Printf("File %s size (%d) exceeded max allowed %d bytes", file.DisplayPath(), file.Length(), sets.MaxSize)
		http.Error(resp, err.Error(), http.StatusForbidden)
		return err
	}

	// Mark as viewed. An existing entry is left alone: rewriting it with its own
	// TimeCode changes nothing, but costs a DB write (fsync) on every range request,
	// i.e. on every seek.
	viewed := false
	for _, v := range sets.ListViewed(t.Hash().HexString()) {
		if v.FileIndex == fileID {
			viewed = true
			break
		}
	}
	if !viewed {
		sets.SetViewed(&sets.Viewed{
			Hash:      t.Hash().HexString(),
			FileIndex: fileID,
		})
	}

	// A fully downloaded file is served from disk: no swarm, no cache, and it
	// keeps working after the torrent is dropped or the server restarts.
	if ServeDownloadedFile(t.Hash().HexString(), fileID, req, resp) {
		return nil
	}

	// While a full download is active or a file is managed by the download
	// system, stream through the download client: its direct-to-disk storage
	// already holds the verified pieces, and the reader prioritizes the pieces
	// around the playback position.
	hashHex := t.Hash().HexString()
	dlTor, release, err := acquireDownloadTorrentForFile(hashHex, fileID, file.Path())
	if err != nil {
		log.Printf("Download stream acquire failed for %s/%d: %v", hashHex, fileID, err)
	}
	if dlTor != nil {
		var dlFile *torrent.File
		for _, f := range dlTor.Files() {
			if f.Path() == file.Path() {
				dlFile = f
				break
			}
		}
		if dlFile != nil {
			watchDownloadFile(hashHex, dlFile)
			reader := dlFile.NewReader()
			if reader == nil {
				unwatchDownloadFile(hashHex, dlFile)
				release()
			} else {
				// Deferred in reverse order of execution: reader.Close and
				// unwatchDownloadFile must finish before release, which may
				// drop the torrent.
				defer release()
				defer unwatchDownloadFile(hashHex, dlFile)
				defer reader.Close()
				reader.SetReadahead(16 << 20)
				// Responsive mode returns chunks before the piece SHA1 is
				// verified, so a corrupt piece from a bad peer reaches the
				// player as a decode error; streaming waits for verified pieces.
				t.serveStream(file, req, resp, streamID, &ctxReader{ctx: req.Context(), r: reader})
				return nil
			}
		} else {
			release()
		}
	}

	// Create reader with context for timeout
	reader := t.NewReader(file)
	if reader == nil {
		// NewReader returns nil only for a torrent closed after the GotInfo check above
		err := errors.New("cannot create torrent reader")
		http.Error(resp, err.Error(), http.StatusServiceUnavailable)
		return err
	}
	// Ensure reader is always closed
	defer t.CloseReader(reader)
	// A read waiting for data must end when the client goes away (players drop the
	// connection on every seek), otherwise the reader outlives the request
	reader.SetContext(req.Context())

	// Responsive mode returns chunks before the piece SHA1 is verified, so a
	// corrupt piece from a bad peer reaches the player as a decode error;
	// streaming waits for verified pieces.
	t.serveStream(file, req, resp, streamID, reader)
	return nil
}

// serveStream writes the shared stream headers and serves the file with Range
// support, logging the connection when debug is enabled.
func (t *Torrent) serveStream(file *torrent.File, req *http.Request, resp http.ResponseWriter, streamID int32, reader io.ReadSeeker) {
	// Log connection
	host, port, clerr := net.SplitHostPort(req.RemoteAddr)

	if sets.BTsets.EnableDebug {
		if clerr != nil {
			log.Printf("[Stream:%d] Connect client (Active streams: %d)", streamID, atomic.LoadInt32(&activeStreams))
		} else {
			log.Printf("[Stream:%d] Connect client %s:%s (Active streams: %d)",
				streamID, host, port, atomic.LoadInt32(&activeStreams))
		}
	}

	// Set response headers
	setStreamHeaders(resp, req, t.Hash().HexString(), file.Path(), t.Timestamp)
	http.ServeContent(resp, req, file.Path(), time.Unix(t.Timestamp, 0), newBufferedStreamReader(reader, 1<<20))

	if sets.BTsets.EnableDebug {
		if clerr != nil {
			log.Printf("[Stream:%d] Disconnect client", streamID)
		} else {
			log.Printf("[Stream:%d] Disconnect client %s:%s", streamID, host, port)
		}
	}
}

// ctxReader makes a torrent.Reader honor the request context: http.ServeContent
// only calls Read, so ReadContext is wired through Read.
type ctxReader struct {
	ctx context.Context
	r   torrent.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) { return c.r.ReadContext(c.ctx, p) }
func (c *ctxReader) Seek(off int64, whence int) (int64, error) {
	return c.r.Seek(off, whence)
}

// setStreamHeaders writes the response headers shared by the swarm stream and
// the disk-backed download stream, so a player sees the same file either way.
func setStreamHeaders(resp http.ResponseWriter, req *http.Request, hashHex, filePath string, timestamp int64) {
	streamTimeout := sets.BTsets.TorrentDisconnectTimeout
	resp.Header().Set("Connection", "close")
	// Set response header for Kodi
	resp.Header().Set("Server", "TorrServer (Portable SDK for UPnP devices)")
	// Add timeout header if configured
	if streamTimeout > 0 {
		resp.Header().Set("X-Stream-Timeout", fmt.Sprintf("%d", streamTimeout))
	}
	// Add ETag
	etag := hex.EncodeToString(fmt.Appendf(nil, "%s/%s", hashHex, filePath))
	resp.Header().Set("ETag", httptoo.EncodeQuotedString(etag))
	// DLNA headers
	resp.Header().Set("transferMode.dlna.org", "Streaming")
	// add MimeType
	mime, err := mt.MimeTypeByPath(filePath)
	if err == nil && mime.IsMedia() {
		resp.Header().Set("content-type", mime.String())
	}
	// DLNA Seek
	if req.Header.Get("getContentFeatures.dlna.org") != "" {
		resp.Header().Set("contentFeatures.dlna.org", dlna.ContentFeatures{
			SupportRange:    true,
			SupportTimeSeek: true,
		}.String())
	}
	if req.Header.Get("Range") != "" {
		resp.Header().Set("Accept-Ranges", "bytes")
	}
}

// GetActiveStreams returns number of currently active streams
func GetActiveStreams() int32 {
	return atomic.LoadInt32(&activeStreams)
}
