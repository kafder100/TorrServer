package torr

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// downloadStorage is a torrent storage backend that writes pieces straight into
// the final files under the download directory. It bypasses the torrstor RAM
// cache used for streaming, so full downloads never occupy the cache.
type downloadStorage struct{}

func (downloadStorage) OpenTorrent(info *metainfo.Info, infoHash metainfo.Hash) (storage.TorrentImpl, error) {
	return newDownloadTorrentImpl(info, infoHash.HexString())
}

func (downloadStorage) Close() error { return nil }

type downloadStorageFile struct {
	rel    string
	full   string
	offset int64
	length int64
}

type downloadTorrentImpl struct {
	mu        sync.Mutex
	hash      string
	files     []downloadStorageFile
	open      map[string]*os.File
	pieces    []byte
	dirty     bool
	lastFlush time.Time
}

func newDownloadTorrentImpl(info *metainfo.Info, hash string) (*downloadTorrentImpl, error) {
	if info == nil {
		return nil, fmt.Errorf("nil torrent info")
	}
	impl := &downloadTorrentImpl{
		hash:      hash,
		open:      make(map[string]*os.File),
		lastFlush: time.Now(),
	}
	var offset int64
	for _, fi := range info.UpvertedFiles() {
		rel := strings.Join(append([]string{info.BestName()}, fi.BestPath()...), "/")
		full, err := downloadFilePath(hash, rel)
		if err != nil || full == "" {
			return nil, fmt.Errorf("unsafe download path %q", rel)
		}
		impl.files = append(impl.files, downloadStorageFile{
			rel:    rel,
			full:   full,
			offset: offset,
			length: fi.Length,
		})
		offset += fi.Length
	}
	impl.pieces = make([]byte, (info.NumPieces()+7)/8)
	if data, err := os.ReadFile(impl.piecesPath()); err == nil && len(data) == len(impl.pieces) {
		copy(impl.pieces, data)
	}
	impl.clearMissingFilePieces(info)
	return impl, nil
}

// clearMissingFilePieces drops completion bits for pieces that extend past the
// end of a file on disk. A file can be deleted or truncated between runs while
// pieces.bin still marks its pieces complete; trusting those bits would make
// the reader loop on EOF instead of re-fetching the data.
func (t *downloadTorrentImpl) clearMissingFilePieces(info *metainfo.Info) {
	pieceLength := info.PieceLength
	if pieceLength <= 0 {
		return
	}
	for i := range t.files {
		sf := &t.files[i]
		var size int64
		if st, err := os.Stat(sf.full); err == nil {
			size = st.Size()
		}
		if size < 0 {
			size = 0
		}
		if size >= sf.length {
			continue
		}
		start := sf.offset + size
		end := sf.offset + sf.length
		if end <= start {
			continue
		}
		p0 := int(start / pieceLength)
		p1 := int((end - 1) / pieceLength)
		for p := p0; p <= p1; p++ {
			t.setPieceComplete(p, false)
		}
	}
}

func (t *downloadTorrentImpl) piecesPath() string {
	return filepath.Join(downloadDirForHash(t.hash), "pieces.bin")
}

func (t *downloadTorrentImpl) pieceComplete(index int) bool {
	if index < 0 || index/8 >= len(t.pieces) {
		return false
	}
	return t.pieces[index/8]&(1<<uint(index%8)) != 0
}

func (t *downloadTorrentImpl) setPieceComplete(index int, complete bool) {
	if index < 0 || index/8 >= len(t.pieces) {
		return
	}
	mask := byte(1 << uint(index%8))
	if complete {
		t.pieces[index/8] |= mask
	} else {
		t.pieces[index/8] &^= mask
	}
	t.dirty = true
}

// flushPieces writes the completion bitmap atomically. The caller must hold t.mu.
func (t *downloadTorrentImpl) flushPieces() error {
	if !t.dirty {
		return nil
	}
	dir := downloadDirForHash(t.hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := t.piecesPath() + ".tmp"
	if err := os.WriteFile(tmp, t.pieces, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, t.piecesPath()); err != nil {
		return err
	}
	t.dirty = false
	t.lastFlush = time.Now()
	return nil
}

func (t *downloadTorrentImpl) Piece(m metainfo.Piece) storage.PieceImpl {
	return &downloadPiece{
		impl:   t,
		index:  m.Index(),
		offset: m.Offset(),
		length: m.Length(),
	}
}

func (t *downloadTorrentImpl) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	var firstErr error
	for path, f := range t.open {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(t.open, path)
	}
	if err := t.flushPieces(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// getFile returns the cached handle for a file, opening it on first use. The
// caller must hold t.mu.
func (t *downloadTorrentImpl) getFile(sf *downloadStorageFile, create bool) (*os.File, error) {
	if f, ok := t.open[sf.full]; ok {
		return f, nil
	}
	flags := os.O_RDWR
	if create {
		if err := os.MkdirAll(filepath.Dir(sf.full), 0o755); err != nil {
			return nil, err
		}
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(sf.full, flags, 0o644)
	if err != nil {
		return nil, err
	}
	t.open[sf.full] = f
	return f, nil
}

type downloadPiece struct {
	impl   *downloadTorrentImpl
	index  int
	offset int64
	length int64
}

func (p *downloadPiece) WriteAt(b []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(b)) > p.length {
		return 0, fmt.Errorf("write out of piece bounds: off=%d len=%d piece=%d", off, len(b), p.length)
	}
	if len(b) == 0 {
		return 0, nil
	}
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()

	abs := p.offset + off
	end := abs + int64(len(b))
	written := 0
	for i := range t.files {
		sf := &t.files[i]
		fileStart := sf.offset
		fileEnd := sf.offset + sf.length
		if fileEnd <= abs || fileStart >= end {
			continue
		}
		writeStart := abs
		if fileStart > writeStart {
			writeStart = fileStart
		}
		writeEnd := end
		if fileEnd < writeEnd {
			writeEnd = fileEnd
		}
		f, err := t.getFile(sf, true)
		if err != nil {
			return written, err
		}
		data := b[writeStart-abs : writeEnd-abs]
		n, err := f.WriteAt(data, writeStart-fileStart)
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (p *downloadPiece) ReadAt(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("read out of piece bounds: off=%d", off)
	}
	if off >= p.length {
		return 0, io.EOF
	}
	if len(b) == 0 {
		return 0, nil
	}
	want := int64(len(b))
	if off+want > p.length {
		want = p.length - off
	}
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()

	abs := p.offset + off
	end := abs + want
	read := 0
	for i := range t.files {
		sf := &t.files[i]
		fileStart := sf.offset
		fileEnd := sf.offset + sf.length
		if fileEnd <= abs || fileStart >= end {
			continue
		}
		readStart := abs
		if fileStart > readStart {
			readStart = fileStart
		}
		readEnd := end
		if fileEnd < readEnd {
			readEnd = fileEnd
		}
		f, err := t.getFile(sf, false)
		if err != nil {
			t.setPieceComplete(p.index, false)
			return read, io.EOF
		}
		dst := b[readStart-abs : readEnd-abs]
		n, err := f.ReadAt(dst, readStart-fileStart)
		read += n
		if err != nil || n < len(dst) {
			t.setPieceComplete(p.index, false)
			return read, io.EOF
		}
	}
	if int64(read) < want {
		t.setPieceComplete(p.index, false)
		return read, io.EOF
	}
	if int64(read) < int64(len(b)) {
		return read, io.EOF
	}
	return read, nil
}

func (p *downloadPiece) MarkComplete() error {
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setPieceComplete(p.index, true)
	if time.Since(t.lastFlush) >= 5*time.Second {
		_ = t.flushPieces()
	}
	return nil
}

func (p *downloadPiece) MarkNotComplete() error {
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setPieceComplete(p.index, false)
	if time.Since(t.lastFlush) >= 5*time.Second {
		_ = t.flushPieces()
	}
	return nil
}

func (p *downloadPiece) Completion() storage.Completion {
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()
	return storage.Completion{Complete: t.pieceComplete(p.index), Ok: true}
}
