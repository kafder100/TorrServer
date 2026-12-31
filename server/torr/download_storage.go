package torr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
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
	downloadStorages.all = append(downloadStorages.all, impl)
	downloadStorages.mu.Unlock()
	return impl, nil
}

func (downloadStorage) Close() error { return nil }

// downloadStorages maps a torrent hash to its open direct-to-disk storage so
// file removal can close the file handle and clear piece bits in memory. all
// keeps every live impl: the map only points at the latest one, but an older
// torrent or stream client may still hold handles for the same hash.
var downloadStorages = struct {
	mu  sync.Mutex
	m   map[string]*downloadTorrentImpl
	all []*downloadTorrentImpl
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

// downloadPieceState is the piece completion bitmap shared by every open
// storage impl of a torrent. A stream client and the download task can each
// open a torrent client for the same hash; with per-impl copies, a closing
// impl would flush its older bitmap over pieces.bin and lose pieces verified
// by the other impl.
type downloadPieceState struct {
	mu        sync.Mutex
	hash      string
	pieces    []byte
	dirty     bool
	lastFlush time.Time
	refs      int
}

var downloadPieceStates = struct {
	mu sync.Mutex
	m  map[string]*downloadPieceState
}{m: make(map[string]*downloadPieceState)}

// acquireDownloadPieceState returns the shared bitmap for hash, loading
// pieces.bin when no storage is open for the torrent yet.
func acquireDownloadPieceState(hash string, numPieces int) *downloadPieceState {
	downloadPieceStates.mu.Lock()
	defer downloadPieceStates.mu.Unlock()
	if st := downloadPieceStates.m[hash]; st != nil {
		st.refs++
		return st
	}
	st := &downloadPieceState{
		hash:      hash,
		pieces:    make([]byte, (numPieces+7)/8),
		lastFlush: time.Now(),
		refs:      1,
	}
	if data, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin")); err == nil && len(data) == len(st.pieces) {
		copy(st.pieces, data)
	}
	downloadPieceStates.m[hash] = st
	return st
}

func releaseDownloadPieceState(st *downloadPieceState) {
	if st == nil {
		return
	}
	downloadPieceStates.mu.Lock()
	defer downloadPieceStates.mu.Unlock()
	st.refs--
	if st.refs <= 0 && downloadPieceStates.m[st.hash] == st {
		delete(downloadPieceStates.m, st.hash)
	}
}

func (s *downloadPieceState) complete(index int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index/8 >= len(s.pieces) {
		return false
	}
	return s.pieces[index/8]&(1<<uint(index%8)) != 0
}

func (s *downloadPieceState) set(index int, complete bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index/8 >= len(s.pieces) {
		return
	}
	mask := byte(1 << uint(index%8))
	if complete {
		s.pieces[index/8] |= mask
	} else {
		s.pieces[index/8] &^= mask
	}
	s.dirty = true
}

type downloadTorrentImpl struct {
	mu            sync.Mutex
	hash          string
	pieceLength   int64
	files         []downloadStorageFile
	open          map[string]*os.File
	state         *downloadPieceState
	stateReleased bool
}

func newDownloadTorrentImpl(info *metainfo.Info, hash string) (*downloadTorrentImpl, error) {
	if info == nil {
		return nil, fmt.Errorf("nil torrent info")
	}
	impl := &downloadTorrentImpl{
		hash:        hash,
		pieceLength: info.PieceLength,
		open:        make(map[string]*os.File),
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
	impl.state = acquireDownloadPieceState(hash, info.NumPieces())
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
// non-deleted file that still has its slice of the piece on disk. A boundary
// piece can span two neighbouring files, so removing one must keep the bit the
// other relies on; a short leftover file that cannot provide its slice is not
// a survivor.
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
		sliceEnd := sf.offset + sf.length
		if pieceEnd < sliceEnd {
			sliceEnd = pieceEnd
		}
		if st, err := os.Stat(sf.full); err == nil && st.Size() >= sliceEnd-sf.offset {
			return true
		}
	}
	return false
}

// repairSharedBoundaryPieces restores completion bits for boundary pieces that
// an earlier file removal cleared even though the surviving neighbour is
// complete on disk. The piece cannot be re-verified because the removed
// neighbour's bytes are gone, so heal it when the surviving file has its full
// size, every other piece is complete, and no other tracked or on-disk file
// overlaps it.
func (t *downloadTorrentImpl) repairSharedBoundaryPieces() {
	if t.pieceLength <= 0 {
		return
	}
	tracked := downloadTrackedPaths(t.hash)
	totalLength := t.torrentLength()
	repaired := false
	for i := range t.files {
		if len(t.healBoundaryPiecesLocked(&t.files[i], tracked, nil, totalLength)) > 0 {
			repaired = true
		}
	}
	if repaired {
		_ = t.flushPieces()
	}
}

// torrentLength returns the total byte length of all files in the torrent.
func (t *downloadTorrentImpl) torrentLength() int64 {
	var total int64
	for i := range t.files {
		if end := t.files[i].offset + t.files[i].length; end > total {
			total = end
		}
	}
	return total
}

// healBoundaryPiecesLocked marks unverifiable boundary pieces of sf complete.
// A piece crossing into a torrent file that is not tracked by the download can
// never pass hash verification because that file's bytes are never written, so
// once sf is full size on disk and every other piece of it is complete the
// boundary piece is healed. active holds the torrent files the download task
// is currently fetching: those must still receive their slice even when the
// file does not exist on disk yet. The caller must hold t.mu.
func (t *downloadTorrentImpl) healBoundaryPiecesLocked(sf *downloadStorageFile, tracked, active map[string]bool, totalLength int64) []int {
	if sf.deleted || sf.length <= 0 || t.pieceLength <= 0 {
		return nil
	}
	st, err := os.Stat(sf.full)
	if err != nil || st.Size() != sf.length {
		return nil
	}
	p0 := int(sf.offset / t.pieceLength)
	p1 := int((sf.offset + sf.length - 1) / t.pieceLength)
	if p1-p0 < 1 {
		return nil
	}
	var healed []int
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
		if !othersComplete || t.pieceSharedWithSurvivingFile(p, sf) || t.pieceOverlapsTrackedFile(p, sf, tracked, active) {
			continue
		}
		t.setPieceComplete(p, true)
		healed = append(healed, p)
	}
	return healed
}

// pieceOverlapsTrackedFile reports whether piece p covers another torrent file
// that the download metadata tracks and that can still be written: either the
// task is fetching it right now (active) or its file already has its slice on
// disk. A tracked neighbour whose file is missing or too short for the slice
// cannot supply those bytes, so it must not block healing forever.
func (t *downloadTorrentImpl) pieceOverlapsTrackedFile(p int, self *downloadStorageFile, tracked, active map[string]bool) bool {
	if len(tracked) == 0 {
		return false
	}
	pieceStart := int64(p) * t.pieceLength
	pieceEnd := pieceStart + t.pieceLength
	for i := range t.files {
		sf := &t.files[i]
		if sf == self || sf.length <= 0 {
			continue
		}
		if sf.offset+sf.length <= pieceStart || sf.offset >= pieceEnd {
			continue
		}
		if !tracked[sf.rel] {
			continue
		}
		if active[sf.rel] {
			return true
		}
		sliceEnd := sf.offset + sf.length
		if pieceEnd < sliceEnd {
			sliceEnd = pieceEnd
		}
		if st, err := os.Stat(sf.full); err == nil && st.Size() >= sliceEnd-sf.offset {
			return true
		}
	}
	return false
}

// healFileBoundaryPieces heals sf's unverifiable boundary pieces and flushes
// the bitmap when a bit changed. tracked and active are passed in so metadata
// I/O does not happen under t.mu.
func (t *downloadTorrentImpl) healFileBoundaryPieces(rel string, tracked, active map[string]bool) []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	sf := t.findFile(rel)
	if sf == nil {
		return nil
	}
	healed := t.healBoundaryPiecesLocked(sf, tracked, active, t.torrentLength())
	if len(healed) > 0 {
		_ = t.flushPieces()
	}
	return healed
}

// removeFile marks a file as deleted, closes its handle and clears the
// completion bits of every piece that overlaps it. The file on disk is left
// untouched; the caller removes it after the storage releases the handle.
func (t *downloadTorrentImpl) removeFile(rel string) []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	sf := t.findFile(rel)
	if sf == nil {
		// A stale impl may still cache the handle even when its file list no
		// longer matches the metadata; close it by the derived full path too.
		if full, err := downloadFilePath(t.hash, rel); err == nil {
			t.closeHandleLocked(full)
		}
		return nil
	}
	sf.deleted = true
	sf.written = 0
	t.closeHandleLocked(sf.full)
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

// downloadStoragesForHash returns every live storage impl for the torrent,
// including one no longer present in the hash map.
func downloadStoragesForHash(hashHex string) []*downloadTorrentImpl {
	downloadStorages.mu.Lock()
	defer downloadStorages.mu.Unlock()
	var impls []*downloadTorrentImpl
	for _, impl := range downloadStorages.all {
		if impl.hash == hashHex {
			impls = append(impls, impl)
		}
	}
	if primary := downloadStorages.m[hashHex]; primary != nil {
		found := false
		for _, impl := range impls {
			if impl == primary {
				found = true
				break
			}
		}
		if !found {
			impls = append(impls, primary)
		}
	}
	return impls
}

// closeHandleLocked closes the cached handle for full when one is open. Windows
// paths are case-insensitive, so a differently-cased cached key still matches.
// The caller must hold t.mu.
func (t *downloadTorrentImpl) closeHandleLocked(full string) bool {
	if full == "" {
		return false
	}
	target := filepath.Clean(full)
	closed := false
	for path, f := range t.open {
		clean := filepath.Clean(path)
		if clean != target && !(runtime.GOOS == "windows" && strings.EqualFold(clean, target)) {
			continue
		}
		_ = f.Close()
		delete(t.open, path)
		closed = true
	}
	return closed
}

// closeFileForPath closes any cached handle for rel and marks the file deleted
// so a later piece read or write cannot reopen it.
func (t *downloadTorrentImpl) closeFileForPath(rel string) bool {
	if t == nil {
		return false
	}
	full, err := downloadFilePath(t.hash, rel)
	t.mu.Lock()
	defer t.mu.Unlock()
	closed := false
	if err == nil {
		closed = t.closeHandleLocked(full)
	}
	if sf := t.findFile(rel); sf != nil {
		sf.deleted = true
		if t.closeHandleLocked(sf.full) {
			closed = true
		}
	}
	return closed
}

// closeDownloadFileHandles closes the path's handle in every storage impl for
// the hash, even one that was overwritten in downloadStorages.m.
func closeDownloadFileHandles(hashHex, relPath string) bool {
	rel := filepath.ToSlash(relPath)
	closed := false
	for _, impl := range downloadStoragesForHash(hashHex) {
		if impl.closeFileForPath(rel) {
			closed = true
		}
	}
	return closed
}

// closeAllDownloadFileHandles releases every handle held for the hash, used
// when the whole download directory is being removed.
func closeAllDownloadFileHandles(hashHex string) {
	for _, impl := range downloadStoragesForHash(hashHex) {
		impl.mu.Lock()
		for path, f := range impl.open {
			_ = f.Close()
			delete(impl.open, path)
		}
		impl.mu.Unlock()
	}
}

// clearDownloadFilePieces clears the piece completion bits for a file, using
// every open storage for the hash so each in-memory bitmap stays in sync and
// each cached file handle is released.
func clearDownloadFilePieces(hashHex, relPath string) []int {
	rel := filepath.ToSlash(relPath)
	impls := downloadStoragesForHash(hashHex)
	if len(impls) == 0 {
		return clearPiecesForFileOnDisk(hashHex, rel)
	}
	var cleared []int
	for _, impl := range impls {
		c := impl.removeFile(rel)
		if len(cleared) == 0 {
			cleared = c
		}
		impl.closeFileForPath(rel)
	}
	return cleared
}

// downloadFileTracked reports whether the file is still listed in the saved
// download metadata. Missing metadata (raw storage tests, legacy data) is
// treated as tracked so plain piece I/O keeps working; an existing metadata
// entry without the file means it was removed and must not be reopened.
func downloadFileTracked(hashHex, rel string) bool {
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return true
	}
	rel = filepath.ToSlash(rel)
	for _, f := range meta.Files {
		if filepath.ToSlash(f.Path) == rel {
			return true
		}
	}
	return false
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

// healDownloadFileBoundaryPieces heals the unverifiable boundary pieces of a
// file in the open download storage and returns the healed piece indices.
// active marks files the task is fetching, whose boundary pieces must stay
// unhealed until their bytes are written.
func healDownloadFileBoundaryPieces(hashHex, relPath string, active map[string]bool) []int {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return nil
	}
	return impl.healFileBoundaryPieces(filepath.ToSlash(relPath), downloadTrackedPaths(hashHex), active)
}

// flushDownloadStorage persists the live piece bitmap when it has unflushed
// changes older than the flush interval. The task loop calls it so pieces
// completed just before a stall are not lost on restart.
func flushDownloadStorage(hashHex string) {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return
	}
	impl.mu.Lock()
	defer impl.mu.Unlock()
	if impl.shouldFlushLocked(5 * time.Second) {
		_ = impl.flushPieces()
	}
}

// flushDownloadStorageNow persists the live piece bitmap regardless of the
// flush interval. The task calls it before reporting the done state so that
// state is backed by pieces.bin on disk.
func flushDownloadStorageNow(hashHex string) error {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return nil
	}
	impl.mu.Lock()
	defer impl.mu.Unlock()
	return impl.flushPieces()
}

// clearDownloadPieces clears completion bits in every open storage impl for
// the hash, falling back to pieces.bin when none is open. It returns the
// pieces whose bit changed.
func clearDownloadPieces(hashHex string, pieces []int) []int {
	if len(pieces) == 0 {
		return nil
	}
	impls := downloadStoragesForHash(hashHex)
	if len(impls) == 0 {
		return clearPiecesOnDisk(hashHex, pieces)
	}
	var cleared []int
	for _, impl := range impls {
		c := impl.clearPieceBits(pieces)
		if len(cleared) == 0 {
			cleared = c
		}
	}
	return cleared
}

// clearPieceBits clears the listed completion bits in the shared bitmap and
// flushes it. It is used when a newly tracked file may not have its bytes in a
// boundary piece that its neighbour completed earlier.
func (t *downloadTorrentImpl) clearPieceBits(pieces []int) []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	var cleared []int
	for _, p := range pieces {
		if !t.pieceComplete(p) {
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

func downloadFileWritten(hashHex, relPath string) int64 {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return 0
	}
	return impl.fileWritten(filepath.ToSlash(relPath))
}

// clearPiecesBeyondFileSize drops completion bits for pieces of rel that
// extend past the file's current size on disk. A truncated file cannot serve
// those pieces, so the bits must go and the torrent has to fetch them again.
func (t *downloadTorrentImpl) clearPiecesBeyondFileSize(rel string) []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	sf := t.findFile(rel)
	if sf == nil || sf.deleted || sf.length <= 0 || t.pieceLength <= 0 {
		return nil
	}
	st, err := os.Stat(sf.full)
	if err != nil || st.Size() >= sf.length {
		return nil
	}
	start := sf.offset + st.Size()
	end := sf.offset + sf.length
	p0 := int(start / t.pieceLength)
	p1 := int((end - 1) / t.pieceLength)
	var cleared []int
	for p := p0; p <= p1; p++ {
		if !t.pieceComplete(p) {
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

// clearDownloadFilePiecesBeyondSize clears truncated-file pieces in the open
// download storage and returns the cleared piece indices.
func clearDownloadFilePiecesBeyondSize(hashHex, relPath string) []int {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return nil
	}
	return impl.clearPiecesBeyondFileSize(filepath.ToSlash(relPath))
}

// piecesSnapshot copies the shared in-memory completion bitmap and piece length.
func (t *downloadTorrentImpl) piecesSnapshot() ([]byte, int64, bool) {
	if t == nil || t.state == nil || t.pieceLength <= 0 {
		return nil, 0, false
	}
	t.state.mu.Lock()
	defer t.state.mu.Unlock()
	if len(t.state.pieces) == 0 {
		return nil, 0, false
	}
	return append([]byte(nil), t.state.pieces...), t.pieceLength, true
}

func (t *downloadTorrentImpl) pieceComplete(index int) bool {
	if t.state == nil {
		return false
	}
	return t.state.complete(index)
}

func (t *downloadTorrentImpl) setPieceComplete(index int, complete bool) {
	if t.state == nil {
		return
	}
	t.state.set(index, complete)
}

// shouldFlushLocked reports whether the shared bitmap has unflushed changes
// older than interval. The caller must hold t.mu.
func (t *downloadTorrentImpl) shouldFlushLocked(interval time.Duration) bool {
	if t.state == nil {
		return false
	}
	t.state.mu.Lock()
	defer t.state.mu.Unlock()
	return t.state.dirty && time.Since(t.state.lastFlush) >= interval
}

// flushPieces writes the shared completion bitmap atomically. The caller must
// hold t.mu.
func (t *downloadTorrentImpl) flushPieces() error {
	if t.state == nil {
		return nil
	}
	s := t.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return nil
	}
	dir := downloadDirForHash(t.hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := t.piecesPath() + ".tmp"
	if err := os.WriteFile(tmp, s.pieces, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, t.piecesPath()); err != nil {
		return err
	}
	s.dirty = false
	s.lastFlush = time.Now()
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
	for i, impl := range downloadStorages.all {
		if impl == t {
			downloadStorages.all = append(downloadStorages.all[:i], downloadStorages.all[i+1:]...)
			break
		}
	}
	downloadStorages.mu.Unlock()
	t.mu.Lock()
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
	release := !t.stateReleased
	t.stateReleased = true
	t.mu.Unlock()
	if release {
		releaseDownloadPieceState(t.state)
	}
	return firstErr
}

// getFile returns the cached handle for a file, opening it on first use. The
// caller must hold t.mu.
func (t *downloadTorrentImpl) getFile(sf *downloadStorageFile, create bool) (*os.File, error) {
	if sf.deleted {
		return nil, os.ErrNotExist
	}
	if f, ok := t.open[sf.full]; ok {
		return f, nil
	}
	if !downloadFileTracked(t.hash, sf.rel) {
		// Do not mark the file deleted here: it may be added to the download
		// metadata later in the same task, and a stale deleted flag would make
		// every later write skip it.
		return nil, os.ErrNotExist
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
			if errors.Is(err, os.ErrNotExist) {
				// The file was removed from the download metadata while this
				// piece was in flight; skip it instead of recreating the file.
				continue
			}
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

// dropPieceWrittenLocked removes the piece's bytes from the per-file partial
// progress, so a verified or rejected piece is neither counted twice nor kept
// as progress after its data is invalid. The caller must hold t.mu.
func (t *downloadTorrentImpl) dropPieceWrittenLocked(pieceStart, pieceEnd int64) {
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
}

func (p *downloadPiece) MarkComplete() error {
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setPieceComplete(p.index, true)
	// The piece's bytes are now counted as verified, so drop them from the
	// partial-written progress to avoid double counting.
	t.dropPieceWrittenLocked(p.offset, p.offset+p.length)
	if t.shouldFlushLocked(5 * time.Second) {
		_ = t.flushPieces()
	}
	return nil
}

func (p *downloadPiece) MarkNotComplete() error {
	t := p.impl
	t.mu.Lock()
	defer t.mu.Unlock()
	t.setPieceComplete(p.index, false)
	// The piece was rejected and will be written again; keeping its written
	// bytes would make progress reach 100% while the piece is still missing.
	t.dropPieceWrittenLocked(p.offset, p.offset+p.length)
	if t.shouldFlushLocked(5 * time.Second) {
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
