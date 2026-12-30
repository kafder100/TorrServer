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
	impl, err := newDownloadTorrentImpl(info, infoHash.HexString())
	if err != nil {
		return nil, err
	}
	downloadStorages.mu.Lock()
	downloadStorages.m[infoHash.HexString()] = impl
	downloadStorages.mu.Unlock()
	return impl, nil
}

func (downloadStorage) Close() error { return nil }

// downloadStorages maps a torrent hash to its open direct-to-disk storage so
// file removal can close the file handle and clear piece bits in memory.
var downloadStorages = struct {
	mu sync.Mutex
	m  map[string]*downloadTorrentImpl
}{m: make(map[string]*downloadTorrentImpl)}

type downloadStorageFile struct {
	rel     string
	full    string
	offset  int64
	length  int64
	deleted bool
	// written counts bytes written for pieces that are not verified yet, so
	// the UI can show progress while a large piece is still downloading.
	written int64
}

type downloadTorrentImpl struct {
	mu          sync.Mutex
	hash        string
	pieceLength int64
	files       []downloadStorageFile
	open        map[string]*os.File
	pieces      []byte
	dirty       bool
	lastFlush   time.Time
}

func newDownloadTorrentImpl(info *metainfo.Info, hash string) (*downloadTorrentImpl, error) {
	if info == nil {
		return nil, fmt.Errorf("nil torrent info")
	}
	impl := &downloadTorrentImpl{
		hash:        hash,
		pieceLength: info.PieceLength,
		open:        make(map[string]*os.File),
		lastFlush:   time.Now(),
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
	impl.repairSharedBoundaryPieces()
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

func (t *downloadTorrentImpl) findFile(rel string) *downloadStorageFile {
	for i := range t.files {
		if t.files[i].rel == rel {
			return &t.files[i]
		}
	}
	return nil
}

// pieceSharedWithSurvivingFile reports whether piece p also covers another
// non-deleted file that still has bytes on disk. A boundary piece can span two
// neighbouring files, so removing one must keep the bit the other relies on.
func (t *downloadTorrentImpl) pieceSharedWithSurvivingFile(p int, removed *downloadStorageFile) bool {
	pieceStart := int64(p) * t.pieceLength
	pieceEnd := pieceStart + t.pieceLength
	for i := range t.files {
		sf := &t.files[i]
		if sf == removed || sf.deleted || sf.length <= 0 {
			continue
		}
		if sf.offset+sf.length <= pieceStart || sf.offset >= pieceEnd {
			continue
		}
		if st, err := os.Stat(sf.full); err == nil && st.Size() > 0 {
			return true
		}
	}
	return false
}

// repairSharedBoundaryPieces restores completion bits for boundary pieces that
// an earlier file removal cleared even though the surviving neighbour is
// complete on disk. The piece cannot be re-verified because the removed
// neighbour's bytes are gone, so heal it when the surviving file has its full
// size, every other piece is complete, and no other file on disk overlaps it.
func (t *downloadTorrentImpl) repairSharedBoundaryPieces() {
	if t.pieceLength <= 0 {
		return
	}
	var totalLength int64
	for i := range t.files {
		if end := t.files[i].offset + t.files[i].length; end > totalLength {
			totalLength = end
		}
	}
	repaired := false
	for i := range t.files {
		sf := &t.files[i]
		if sf.deleted || sf.length <= 0 {
			continue
		}
		st, err := os.Stat(sf.full)
		if err != nil || st.Size() != sf.length {
			continue
		}
		p0 := int(sf.offset / t.pieceLength)
		p1 := int((sf.offset + sf.length - 1) / t.pieceLength)
		if p1-p0 < 1 {
			continue
		}
		for p := p0; p <= p1; p++ {
			if t.pieceComplete(p) {
				continue
			}
			rawStart := int64(p) * t.pieceLength
			rawEnd := rawStart + t.pieceLength
			if rawEnd > totalLength {
				rawEnd = totalLength
			}
			if rawStart >= sf.offset && rawEnd <= sf.offset+sf.length {
				continue
			}
			othersComplete := true
			for q := p0; q <= p1; q++ {
				if q != p && !t.pieceComplete(q) {
					othersComplete = false
					break
				}
			}
			if !othersComplete || t.pieceSharedWithSurvivingFile(p, sf) {
				continue
			}
			t.setPieceComplete(p, true)
			repaired = true
		}
	}
	if repaired {
		_ = t.flushPieces()
	}
}

// removeFile marks a file as deleted, closes its handle and clears the
// completion bits of every piece that overlaps it. The file on disk is left
// untouched; the caller removes it after the storage releases the handle.
func (t *downloadTorrentImpl) removeFile(rel string) []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	sf := t.findFile(rel)
	if sf == nil {
		return nil
	}
	sf.deleted = true
	sf.written = 0
	if f, ok := t.open[sf.full]; ok {
		_ = f.Close()
		delete(t.open, sf.full)
	}
	if sf.length <= 0 || t.pieceLength <= 0 {
		return nil
	}
	p0 := int(sf.offset / t.pieceLength)
	p1 := int((sf.offset + sf.length - 1) / t.pieceLength)
	var cleared []int
	for p := p0; p <= p1; p++ {
		if !t.pieceComplete(p) || t.pieceSharedWithSurvivingFile(p, sf) {
			continue
		}
		t.setPieceComplete(p, false)
		cleared = append(cleared, p)
	}
	if len(cleared) > 0 {
		_ = t.flushPieces()
	}
	return cleared
}

func downloadStorageForHash(hashHex string) *downloadTorrentImpl {
	downloadStorages.mu.Lock()
	defer downloadStorages.mu.Unlock()
	return downloadStorages.m[hashHex]
}

// clearDownloadFilePieces clears the piece completion bits for a file, using
// the open storage when available so its in-memory bitmap stays in sync.
func clearDownloadFilePieces(hashHex, relPath string) []int {
	rel := filepath.ToSlash(relPath)
	if impl := downloadStorageForHash(hashHex); impl != nil {
		return impl.removeFile(rel)
	}
	return clearPiecesForFileOnDisk(hashHex, rel)
}

// fileWritten returns bytes written to a file for pieces that are not verified
// yet. It is progress for the UI only; completeness still comes from pieces.bin.
func (t *downloadTorrentImpl) fileWritten(rel string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	sf := t.findFile(rel)
	if sf == nil || sf.deleted || sf.written <= 0 {
		return 0
	}
	if sf.written > sf.length {
		return sf.length
	}
	return sf.written
}

func downloadFileWritten(hashHex, relPath string) int64 {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return 0
	}
	return impl.fileWritten(filepath.ToSlash(relPath))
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
	downloadStorages.mu.Lock()
	if downloadStorages.m[t.hash] == t {
		delete(downloadStorages.m, t.hash)
	}
	downloadStorages.mu.Unlock()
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
		if sf.deleted {
			continue
		}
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
		sf.written += int64(n)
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
		if sf.deleted {
			continue
		}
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
	// The piece's bytes are now counted as verified, so drop them from the
	// partial-written progress to avoid double counting.
	pieceStart := p.offset
	pieceEnd := p.offset + p.length
	for i := range t.files {
		sf := &t.files[i]
		start := pieceStart
		if sf.offset > start {
			start = sf.offset
		}
		end := pieceEnd
		if sf.offset+sf.length < end {
			end = sf.offset + sf.length
		}
		if end > start {
			sf.written -= end - start
			if sf.written < 0 {
				sf.written = 0
			}
		}
	}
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
