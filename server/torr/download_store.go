package torr

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"server/settings"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// DownloadFileMeta describes one file of a torrent saved by the download manager.
type DownloadFileMeta struct {
	Id       int    `json:"id"`
	Path     string `json:"path"`
	Length   int64  `json:"length"`
	Selected bool   `json:"selected,omitempty"`
	// Paused marks a file that is still selected but was removed from the
	// active target set, so it survives a restart as paused instead of stopped.
	Paused bool `json:"paused,omitempty"`
}

// DownloadMeta is stored next to the downloaded files as torrent.json. It keeps
// enough of the torrent to serve the files from disk and to re-add the torrent
// after a restart without waiting for the swarm.
type DownloadMeta struct {
	Hash      string             `json:"hash"`
	Name      string             `json:"name"`
	Title     string             `json:"title,omitempty"`
	Poster    string             `json:"poster,omitempty"`
	Category  string             `json:"category,omitempty"`
	Trackers  [][]string         `json:"trackers,omitempty"`
	InfoBytes []byte             `json:"info_bytes,omitempty"`
	Files     []DownloadFileMeta `json:"files"`
	Created   int64              `json:"created"`
}

// mergeDownloadFiles merges two file lists, keeping existing entries and
// appending new ones without duplicates (matched by id or path).
func mergeDownloadFiles(existing, added []DownloadFileMeta) []DownloadFileMeta {
	merged := make([]DownloadFileMeta, 0, len(existing)+len(added))
	ids := make(map[int]bool, len(existing)+len(added))
	paths := make(map[string]bool, len(existing)+len(added))
	add := func(f DownloadFileMeta) {
		if ids[f.Id] || paths[f.Path] {
			return
		}
		ids[f.Id] = true
		paths[f.Path] = true
		merged = append(merged, f)
	}
	for _, f := range existing {
		add(f)
	}
	for _, f := range added {
		add(f)
	}
	return merged
}

// downloadMetaFile returns the metadata entry for a file id, or nil.
func downloadMetaFile(meta *DownloadMeta, index int) *DownloadFileMeta {
	if meta == nil {
		return nil
	}
	for i := range meta.Files {
		if meta.Files[i].Id == index {
			return &meta.Files[i]
		}
	}
	return nil
}

// pieceSharedWithOtherFileOnDisk reports whether a piece overlaps a torrent
// file other than relPath that still has bytes on disk. A boundary piece can
// span two neighbouring files, so clearing it for one file must not drop the
// completion bit the surviving neighbour still relies on.
func pieceSharedWithOtherFileOnDisk(hashHex string, files map[string]downloadInfoFile, relPath string, pieceStart, pieceEnd int64) bool {
	rel := filepath.ToSlash(relPath)
	for otherRel, of := range files {
		if otherRel == rel || of.length <= 0 {
			continue
		}
		if of.offset+of.length <= pieceStart || of.offset >= pieceEnd {
			continue
		}
		full, err := downloadFilePath(hashHex, otherRel)
		if err != nil {
			continue
		}
		// The neighbour only keeps the piece alive when its own slice of the
		// piece is on disk; a short leftover file cannot provide those bytes.
		sliceEnd := of.offset + of.length
		if pieceEnd < sliceEnd {
			sliceEnd = pieceEnd
		}
		if st, err := os.Stat(full); err == nil && st.Size() >= sliceEnd-of.offset {
			return true
		}
	}
	return false
}

// pieceOverlapsTrackedFile reports whether a piece overlaps another torrent
// file that is still listed in torrent.json and has bytes on disk (a live or
// complete neighbour). A tracked neighbour whose file is missing or still zero
// bytes cannot be written by anyone else, so it must not block healing.
func pieceOverlapsTrackedFile(hashHex string, files map[string]downloadInfoFile, tracked map[string]bool, relPath string, pieceStart, pieceEnd int64) bool {
	rel := filepath.ToSlash(relPath)
	for otherRel, of := range files {
		if otherRel == rel || of.length <= 0 || !tracked[otherRel] {
			continue
		}
		if of.offset+of.length <= pieceStart || of.offset >= pieceEnd {
			continue
		}
		full, err := downloadFilePath(hashHex, otherRel)
		if err != nil {
			continue
		}
		sliceEnd := of.offset + of.length
		if pieceEnd < sliceEnd {
			sliceEnd = pieceEnd
		}
		if st, err := os.Stat(full); err == nil && st.Size() >= sliceEnd-of.offset {
			return true
		}
	}
	return false
}

// verifyPieceOnDisk hashes piece p from the torrent files on disk and compares
// it with the metainfo SHA1. It returns false when any overlapping file is
// missing or too short for its slice, because such a piece cannot match.
func verifyPieceOnDisk(hashHex string, info *metainfo.Info, files map[string]downloadInfoFile, p int) bool {
	if info == nil || info.PieceLength <= 0 || p < 0 || p >= info.NumPieces() {
		return false
	}
	if len(info.Pieces) < (p+1)*20 {
		return false
	}
	pieceStart := int64(p) * info.PieceLength
	pieceEnd := pieceStart + info.PieceLength
	var totalLength int64
	for _, of := range files {
		if end := of.offset + of.length; end > totalLength {
			totalLength = end
		}
	}
	if pieceEnd > totalLength {
		pieceEnd = totalLength
	}
	length := pieceEnd - pieceStart
	if length <= 0 {
		return false
	}
	type pieceSlice struct {
		full      string
		fileAt    int64
		pieceAt   int64
		sliceSize int64
	}
	var slices []pieceSlice
	for rel, of := range files {
		if of.length <= 0 || of.offset+of.length <= pieceStart || of.offset >= pieceEnd {
			continue
		}
		a := pieceStart
		if of.offset > a {
			a = of.offset
		}
		b := pieceEnd
		if of.offset+of.length < b {
			b = of.offset + of.length
		}
		full, err := downloadFilePath(hashHex, rel)
		if err != nil {
			return false
		}
		slices = append(slices, pieceSlice{full: full, fileAt: a - of.offset, pieceAt: a - pieceStart, sliceSize: b - a})
	}
	sort.Slice(slices, func(i, j int) bool { return slices[i].pieceAt < slices[j].pieceAt })
	h := sha1.New()
	buf := make([]byte, 64*1024)
	var pos int64
	for _, s := range slices {
		if s.pieceAt != pos {
			return false
		}
		f, err := os.Open(s.full)
		if err != nil {
			return false
		}
		n, err := io.CopyBuffer(h, io.NewSectionReader(f, s.fileAt, s.sliceSize), buf)
		_ = f.Close()
		if err != nil || n != s.sliceSize {
			return false
		}
		pos += s.sliceSize
	}
	if pos != length {
		return false
	}
	want := info.Pieces[p*20 : (p+1)*20]
	return bytes.Equal(h.Sum(nil), want)
}

// fileBoundaryPieces returns the piece indices of fi that also cover another
// torrent file. A piece entirely inside the file was hash-verified by the
// client when downloaded; a shared boundary piece can be marked complete
// while this file's own slice of it is still zeros.
func fileBoundaryPieces(info *metainfo.Info, files map[string]downloadInfoFile, fi downloadInfoFile) []int {
	if info == nil || info.PieceLength <= 0 || fi.length <= 0 {
		return nil
	}
	var totalLength int64
	for _, of := range files {
		if end := of.offset + of.length; end > totalLength {
			totalLength = end
		}
	}
	p0 := int(fi.offset / info.PieceLength)
	p1 := int((fi.offset + fi.length - 1) / info.PieceLength)
	var pieces []int
	for p := p0; p <= p1; p++ {
		if p != p0 && p != p1 {
			continue
		}
		pieceStart := int64(p) * info.PieceLength
		pieceEnd := pieceStart + info.PieceLength
		if pieceEnd > totalLength {
			pieceEnd = totalLength
		}
		overlaps := 0
		for _, of := range files {
			if of.length <= 0 {
				continue
			}
			if of.offset+of.length > pieceStart && of.offset < pieceEnd {
				overlaps++
			}
		}
		if overlaps > 1 {
			pieces = append(pieces, p)
		}
	}
	return pieces
}

// pieceRepairableByFetch reports whether fetching piece p again can produce a
// valid hash. Only tracked files are written by a fetch, so an overlapping
// untracked file must already cover its slice on disk; a removed neighbour
// with no bytes leaves a slice no fetch can rewrite.
func pieceRepairableByFetch(hashHex string, info *metainfo.Info, files map[string]downloadInfoFile, tracked map[string]bool, p int) bool {
	pieceStart := int64(p) * info.PieceLength
	pieceEnd := pieceStart + info.PieceLength
	for rel, of := range files {
		if of.length <= 0 || of.offset+of.length <= pieceStart || of.offset >= pieceEnd {
			continue
		}
		if tracked[rel] {
			continue
		}
		sliceEnd := of.offset + of.length
		if pieceEnd < sliceEnd {
			sliceEnd = pieceEnd
		}
		full, err := downloadFilePath(hashHex, rel)
		if err != nil {
			return false
		}
		st, err := os.Stat(full)
		if err != nil || st.Size() < sliceEnd-of.offset {
			return false
		}
	}
	return true
}

// currentDownloadBitmap returns the live completion bitmap of an open download
// storage or, when none is open, the persisted pieces.bin.
func currentDownloadBitmap(hashHex string, info *metainfo.Info) []byte {
	if bits, pieceLen, ok := downloadStorageBitmap(hashHex); ok && pieceLen == info.PieceLength {
		return bits
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hashHex), "pieces.bin"))
	if err != nil || len(bits) != (info.NumPieces()+7)/8 {
		return nil
	}
	return bits
}

// auditDownloadFileBoundaryPieces verifies the shared boundary pieces of
// relPath against the metainfo SHA1 and clears the completion bit of any piece
// whose on-disk bytes do not hash correctly and can be fixed by fetching it
// again. This recovers a piece that was healed while the neighbour was not
// tracked yet: the bit is persisted but this file's slice was never written.
func auditDownloadFileBoundaryPieces(hashHex, relPath string) []int {
	info, files, tracked, ok := loadDownloadInfo(hashHex)
	if !ok || info == nil || info.PieceLength <= 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	fi, ok := files[rel]
	if !ok || fi.length <= 0 {
		return nil
	}
	bits := currentDownloadBitmap(hashHex, info)
	if bits == nil {
		return nil
	}
	var mismatched []int
	for _, p := range fileBoundaryPieces(info, files, fi) {
		if p/8 >= len(bits) || bits[p/8]&(1<<uint(p%8)) == 0 {
			continue
		}
		if verifyPieceOnDisk(hashHex, info, files, p) {
			continue
		}
		if !pieceRepairableByFetch(hashHex, info, files, tracked, p) {
			continue
		}
		mismatched = append(mismatched, p)
	}
	if len(mismatched) == 0 {
		return nil
	}
	return clearDownloadPieces(hashHex, mismatched)
}

// clearPiecesForFileOnDisk clears the completion bits of every piece that
// overlaps the file in pieces.bin. It is used when a file is removed while no
// download storage is open for the torrent.
func clearPiecesForFileOnDisk(hashHex, relPath string) []int {
	info, files, _, ok := loadDownloadInfo(hashHex)
	if !ok || info == nil || info.PieceLength <= 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	fi, ok := files[rel]
	if !ok || fi.length <= 0 {
		return nil
	}
	bitsPath := filepath.Join(downloadDirForHash(hashHex), "pieces.bin")
	bits, err := os.ReadFile(bitsPath)
	if err != nil || len(bits) != (info.NumPieces()+7)/8 {
		return nil
	}
	p0 := int(fi.offset / info.PieceLength)
	p1 := int((fi.offset + fi.length - 1) / info.PieceLength)
	var cleared []int
	for p := p0; p <= p1; p++ {
		if p/8 >= len(bits) {
			break
		}
		mask := byte(1 << uint(p%8))
		if bits[p/8]&mask == 0 {
			continue
		}
		pieceStart := int64(p) * info.PieceLength
		if pieceSharedWithOtherFileOnDisk(hashHex, files, rel, pieceStart, pieceStart+info.PieceLength) {
			continue
		}
		bits[p/8] &^= mask
		cleared = append(cleared, p)
	}
	if len(cleared) == 0 {
		return nil
	}
	if !writePiecesBitmap(hashHex, bits) {
		return nil
	}
	return cleared
}

// piecesFileMu serialises read-modified-write of pieces.bin when no storage
// impl is open, so concurrent status polls cannot lose a cleared bit or race
// on the temporary file.
var piecesFileMu sync.Mutex

// writePiecesBitmap atomically replaces pieces.bin with bits.
func writePiecesBitmap(hashHex string, bits []byte) bool {
	piecesFileMu.Lock()
	defer piecesFileMu.Unlock()
	return writePiecesBitmapLocked(hashHex, bits)
}

func writePiecesBitmapLocked(hashHex string, bits []byte) bool {
	bitsPath := filepath.Join(downloadDirForHash(hashHex), "pieces.bin")
	tmp := bitsPath + ".tmp"
	if err := os.WriteFile(tmp, bits, 0o644); err != nil {
		return false
	}
	if err := os.Rename(tmp, bitsPath); err != nil {
		return false
	}
	return true
}

// clearPiecesOnDisk clears the given piece bits in pieces.bin when no download
// storage is open, returning the pieces whose bit changed.
func clearPiecesOnDisk(hashHex string, pieces []int) []int {
	if len(pieces) == 0 {
		return nil
	}
	info, _, _, ok := loadDownloadInfo(hashHex)
	if !ok || info == nil || info.PieceLength <= 0 {
		return nil
	}
	bitsPath := filepath.Join(downloadDirForHash(hashHex), "pieces.bin")
	piecesFileMu.Lock()
	defer piecesFileMu.Unlock()
	bits, err := os.ReadFile(bitsPath)
	if err != nil || len(bits) != (info.NumPieces()+7)/8 {
		return nil
	}
	var cleared []int
	for _, p := range pieces {
		if p < 0 || p/8 >= len(bits) {
			continue
		}
		mask := byte(1 << uint(p%8))
		if bits[p/8]&mask == 0 {
			continue
		}
		bits[p/8] &^= mask
		cleared = append(cleared, p)
	}
	if len(cleared) == 0 {
		return nil
	}
	if !writePiecesBitmapLocked(hashHex, bits) {
		return nil
	}
	return cleared
}

// boundaryPiecesOverlappingTrackedFile returns the pieces that overlap relPath
// and another tracked torrent file. A neighbour download completes such a
// piece before relPath is tracked, when relPath's bytes are skipped because the
// file is unknown; the bit must be cleared so the piece is fetched again and
// both files' bytes are written and verified.
func boundaryPiecesOverlappingTrackedFile(hashHex, relPath string, tracked map[string]bool) []int {
	info, files, _, ok := loadDownloadInfo(hashHex)
	if !ok || info == nil || info.PieceLength <= 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	fi, ok := files[rel]
	if !ok || fi.length <= 0 {
		return nil
	}
	var totalLength int64
	for _, of := range files {
		if end := of.offset + of.length; end > totalLength {
			totalLength = end
		}
	}
	p0 := int(fi.offset / info.PieceLength)
	p1 := int((fi.offset + fi.length - 1) / info.PieceLength)
	var pieces []int
	for p := p0; p <= p1; p++ {
		pieceStart := int64(p) * info.PieceLength
		pieceEnd := pieceStart + info.PieceLength
		if pieceEnd > totalLength {
			pieceEnd = totalLength
		}
		if pieceStart >= fi.offset && pieceEnd <= fi.offset+fi.length {
			continue
		}
		for otherRel, of := range files {
			if otherRel == rel || of.length <= 0 || !tracked[otherRel] {
				continue
			}
			if of.offset+of.length > pieceStart && of.offset < pieceEnd {
				pieces = append(pieces, p)
				break
			}
		}
	}
	return pieces
}

// clearNewFileBoundaryPieces clears boundary pieces that newly tracked files
// share with other tracked files. Without this a piece completed earlier by the
// neighbour keeps its bit while the new file's slice of it is still unwritten
// (zeros), so the file is reported complete yet corrupted at its start.
func clearNewFileBoundaryPieces(hashHex string, addedPaths []string, tracked map[string]bool) []int {
	var pieces []int
	seen := make(map[int]bool)
	for _, rel := range addedPaths {
		for _, p := range boundaryPiecesOverlappingTrackedFile(hashHex, rel, tracked) {
			if seen[p] {
				continue
			}
			seen[p] = true
			pieces = append(pieces, p)
		}
	}
	if len(pieces) == 0 {
		return nil
	}
	return clearDownloadPieces(hashHex, pieces)
}

// trackedPathsFromFiles returns the slash-separated paths kept in a metadata
// file list.
func trackedPathsFromFiles(files []DownloadFileMeta) map[string]bool {
	tracked := make(map[string]bool, len(files))
	for _, f := range files {
		tracked[filepath.ToSlash(f.Path)] = true
	}
	return tracked
}

// addedDownloadPaths returns the paths present in merged but not in existing,
// i.e. the files newly tracked by a download request.
func addedDownloadPaths(existing, merged []DownloadFileMeta) []string {
	have := make(map[string]bool, len(existing))
	for _, f := range existing {
		have[filepath.ToSlash(f.Path)] = true
	}
	var added []string
	for _, f := range merged {
		p := filepath.ToSlash(f.Path)
		if have[p] {
			continue
		}
		have[p] = true
		added = append(added, f.Path)
	}
	return added
}

func downloadDirForHash(hashHex string) string {
	return filepath.Join(settings.DownloadDir(), hashHex)
}

func downloadMetaPath(hashHex string) string {
	return filepath.Join(downloadDirForHash(hashHex), "torrent.json")
}

// LoadDownloadMeta reads torrent.json for the given info hash.
func LoadDownloadMeta(hashHex string) (*DownloadMeta, error) {
	data, err := os.ReadFile(downloadMetaPath(hashHex))
	if err != nil {
		return nil, err
	}
	var meta DownloadMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func saveDownloadMeta(meta *DownloadMeta) error {
	dir := downloadDirForHash(meta.Hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := downloadMetaPath(meta.Hash) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, downloadMetaPath(meta.Hash))
}

// sanitizeDownloadRelPath makes a torrent file path safe to use on Windows and
// POSIX: invalid characters become '_' and "." / ".." components are replaced.
func sanitizeDownloadRelPath(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, p := range parts {
		p = strings.Map(func(r rune) rune {
			if r < 32 || strings.ContainsRune(`<>:"|?*`, r) {
				return '_'
			}
			return r
		}, p)
		p = strings.TrimRight(p, ". ")
		if p == "" || p == "." || p == ".." {
			p = "_"
		}
		parts[i] = p
	}
	return filepath.FromSlash(strings.Join(parts, "/"))
}

// downloadFilePath resolves a torrent-relative path inside the torrent's
// download directory and rejects anything that escapes it.
func downloadFilePath(hashHex, rel string) (string, error) {
	base := downloadDirForHash(hashHex)
	full := filepath.Join(base, sanitizeDownloadRelPath(rel))
	relCheck, err := filepath.Rel(base, full)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe download path %q", rel)
	}
	return full, nil
}

// downloadInfoFile is a file's position inside the torrent's byte stream.
type downloadInfoFile struct {
	offset int64
	length int64
}

type downloadInfoCacheEntry struct {
	metaMod  time.Time
	metaSize int64
	info     *metainfo.Info
	files    map[string]downloadInfoFile
	tracked  map[string]bool
}

// downloadInfoCache keeps the parsed metainfo.Info per torrent.json path.
// torrent.json embeds info_bytes and is ~1.4 MB, so re-parsing it on every
// progress tick would be wasteful. Entries are invalidated by mtime and size.
var downloadInfoCache = struct {
	mu      sync.Mutex
	entries map[string]*downloadInfoCacheEntry
}{entries: make(map[string]*downloadInfoCacheEntry)}

// loadDownloadInfo returns the parsed torrent info, the per-file offsets keyed
// by slash-separated torrent path and the paths still listed in the saved
// download metadata. It reports false when torrent.json is missing or carries
// no decodable info_bytes.
func loadDownloadInfo(hashHex string) (*metainfo.Info, map[string]downloadInfoFile, map[string]bool, bool) {
	metaPath := downloadMetaPath(hashHex)
	st, err := os.Stat(metaPath)
	if err != nil {
		return nil, nil, nil, false
	}
	downloadInfoCache.mu.Lock()
	if e := downloadInfoCache.entries[metaPath]; e != nil && e.metaMod.Equal(st.ModTime()) && e.metaSize == st.Size() {
		info, files, tracked := e.info, e.files, e.tracked
		downloadInfoCache.mu.Unlock()
		if info == nil {
			return nil, nil, nil, false
		}
		return info, files, tracked, true
	}
	downloadInfoCache.mu.Unlock()

	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return nil, nil, nil, false
	}
	var info *metainfo.Info
	var files map[string]downloadInfoFile
	var tracked map[string]bool
	if len(meta.InfoBytes) > 0 {
		var parsed metainfo.Info
		if err := bencode.Unmarshal(meta.InfoBytes, &parsed); err == nil {
			info = &parsed
			files = make(map[string]downloadInfoFile)
			var offset int64
			for _, fi := range parsed.UpvertedFiles() {
				rel := strings.Join(append([]string{parsed.BestName()}, fi.BestPath()...), "/")
				files[filepath.ToSlash(rel)] = downloadInfoFile{offset: offset, length: fi.Length}
				offset += fi.Length
			}
			tracked = make(map[string]bool, len(meta.Files))
			for _, f := range meta.Files {
				tracked[filepath.ToSlash(f.Path)] = true
			}
		}
	}
	downloadInfoCache.mu.Lock()
	if len(downloadInfoCache.entries) >= 128 {
		downloadInfoCache.entries = make(map[string]*downloadInfoCacheEntry)
	}
	downloadInfoCache.entries[metaPath] = &downloadInfoCacheEntry{
		metaMod:  st.ModTime(),
		metaSize: st.Size(),
		info:     info,
		files:    files,
		tracked:  tracked,
	}
	downloadInfoCache.mu.Unlock()
	if info == nil {
		return nil, nil, nil, false
	}
	return info, files, tracked, true
}

// downloadTrackedPaths returns the torrent file paths kept in the saved
// download metadata, using the cached metadata parse. It returns nil when the
// metadata cannot be parsed.
func downloadTrackedPaths(hashHex string) map[string]bool {
	_, _, tracked, ok := loadDownloadInfo(hashHex)
	if !ok {
		return nil
	}
	return tracked
}

// boundaryAuditCache memoises the SHA1 verification of complete boundary
// pieces so the 1.5s status poll does not re-read up to 4 MB per piece on every
// request. Entries are keyed by torrent, file, piece, bitmap contents and the
// mtimes/sizes of every overlapping file, so clearing a bit, refetching a piece
// or touching any file invalidates the entry.
var boundaryAuditCache = struct {
	mu      sync.Mutex
	entries map[string]bool
}{entries: make(map[string]bool)}

const maxBoundaryAuditEntries = 1024

// boundaryAuditKey builds the cache key for piece p of relPath: the torrent,
// file, piece, the whole completion bitmap (a single bit change invalidates
// the audit; the bitmap is a few KB) and the size/mtime of every file
// overlapping the piece.
func boundaryAuditKey(hashHex, relPath string, p int, bits []byte, files map[string]downloadInfoFile, info *metainfo.Info) string {
	pieceStart := int64(p) * info.PieceLength
	pieceEnd := pieceStart + info.PieceLength
	h := sha1.New()
	fmt.Fprintf(h, "%s|%s|%d|%x|", hashHex, relPath, p, sha1.Sum(bits))
	for otherRel, of := range files {
		if of.length <= 0 || of.offset+of.length <= pieceStart || of.offset >= pieceEnd {
			continue
		}
		full, err := downloadFilePath(hashHex, otherRel)
		if err != nil {
			continue
		}
		fmt.Fprintf(h, "%s|%d|%d|", otherRel, of.offset, of.length)
		if st, err := os.Stat(full); err == nil {
			fmt.Fprintf(h, "%d|%d|", st.Size(), st.ModTime().UnixNano())
		} else {
			h.Write([]byte("missing|"))
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// zeroPieceHash reports whether piece p carries an all-zero SHA1, which only
// happens in fixtures built without real piece hashes. Such a piece cannot be
// verified, so the boundary audit trusts its completion bit instead of
// clearing it.
func zeroPieceHash(info *metainfo.Info, p int) bool {
	if info == nil || len(info.Pieces) < (p+1)*20 {
		return true
	}
	for _, b := range info.Pieces[p*20 : (p+1)*20] {
		if b != 0 {
			return false
		}
	}
	return true
}

// verifiedBoundaryPieces verifies every boundary piece of fi that is marked
// complete in bits against the metainfo SHA1. It returns the pieces whose
// on-disk bytes hash correctly; a piece whose bytes are missing, short or
// corrupted is absent from the result and, when fetching it again can produce
// a valid hash, its completion bit is cleared so the next start re-fetches it.
// Results are cached on the bitmap and overlapping file mtimes, so the status
// poll hashes a boundary piece only once per change.
func verifiedBoundaryPieces(hashHex string, info *metainfo.Info, files map[string]downloadInfoFile, tracked map[string]bool, bits []byte, relPath string, fi downloadInfoFile) map[int]bool {
	pieces := fileBoundaryPieces(info, files, fi)
	if len(pieces) == 0 {
		return nil
	}
	rel := filepath.ToSlash(relPath)
	okPieces := make(map[int]bool, len(pieces))
	var wrong []int
	for _, p := range pieces {
		if p/8 >= len(bits) || bits[p/8]&(1<<uint(p%8)) == 0 {
			continue
		}
		key := boundaryAuditKey(hashHex, rel, p, bits, files, info)
		boundaryAuditCache.mu.Lock()
		ok, cached := boundaryAuditCache.entries[key]
		boundaryAuditCache.mu.Unlock()
		if cached {
			if ok {
				okPieces[p] = true
			}
			continue
		}
		if zeroPieceHash(info, p) {
			// A fixture with an all-zero piece hash has nothing to verify
			// against; trust it instead of clearing every bit.
			ok = true
		} else {
			ok = verifyPieceOnDisk(hashHex, info, files, p)
		}
		if ok {
			okPieces[p] = true
		} else if pieceRepairableByFetch(hashHex, info, files, tracked, p) {
			wrong = append(wrong, p)
		}
		boundaryAuditCache.mu.Lock()
		if len(boundaryAuditCache.entries) >= maxBoundaryAuditEntries {
			boundaryAuditCache.entries = make(map[string]bool)
		}
		boundaryAuditCache.entries[key] = ok
		boundaryAuditCache.mu.Unlock()
	}
	if len(wrong) > 0 {
		clearDownloadPieces(hashHex, wrong)
	}
	return okPieces
}

// downloadedFileStateFromBitmap computes a file's progress from the piece
// completion bitmap written by downloadStorage. It returns ok=false when the
// torrent info or pieces.bin is unavailable, so the caller can fall back to the
// size-based check used by older reader-based downloads.
func downloadedFileStateFromBitmap(hashHex, relPath string, length int64) (int64, bool, bool) {
	info, files, tracked, ok := loadDownloadInfo(hashHex)
	if !ok {
		return 0, false, false
	}
	fi, ok := files[filepath.ToSlash(relPath)]
	if !ok || fi.length != length {
		return 0, false, false
	}
	if length == 0 {
		return 0, true, true
	}
	if info.PieceLength <= 0 {
		return 0, false, false
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hashHex), "pieces.bin"))
	if err != nil {
		return 0, false, false
	}
	if len(bits) != (info.NumPieces()+7)/8 {
		// A mismatched bitmap is ignored by downloadStorage as well, so every
		// piece has to be fetched again.
		return 0, false, true
	}
	return downloadedFileStateFromBits(hashHex, info, files, tracked, bits, relPath, length)
}

// downloadedFileStateFromBits computes a file's verified bytes and
// completeness from a piece completion bitmap. tracked marks the torrent files
// still kept by the download metadata; a boundary piece whose only overlapping
// neighbours are untracked can never pass hash verification, so it is healed
// once the file is full size and all its other pieces are complete.
func downloadedFileStateFromBits(hashHex string, info *metainfo.Info, files map[string]downloadInfoFile, tracked map[string]bool, bits []byte, relPath string, length int64) (int64, bool, bool) {
	fi, ok := files[filepath.ToSlash(relPath)]
	if !ok || fi.length != length {
		return 0, false, false
	}
	if length == 0 {
		return 0, true, true
	}
	pieceLen := info.PieceLength
	if pieceLen <= 0 {
		return 0, false, false
	}
	dest, err := downloadFilePath(hashHex, relPath)
	if err != nil {
		return 0, false, true
	}
	var size int64
	if st, err := os.Stat(dest); err == nil {
		size = st.Size()
	}
	start := fi.offset
	end := fi.offset + length
	p0 := int(start / pieceLen)
	p1 := int((end - 1) / pieceLen)
	var totalLength int64
	for _, of := range files {
		if fileEnd := of.offset + of.length; fileEnd > totalLength {
			totalLength = fileEnd
		}
	}
	type pieceSpan struct {
		rawStart int64
		rawEnd   int64
		start    int64
		end      int64
		boundary bool
		ok       bool
	}
	spans := make([]pieceSpan, 0, p1-p0+1)
	// Boundary pieces are shared with a neighbour file, so a complete bit can
	// be set while this file's own slice of the piece is still zeros (a healed
	// piece fetched before this file was tracked). Hash those pieces on disk
	// and clear wrong bits so the next start re-fetches them.
	boundaryOK := verifiedBoundaryPieces(hashHex, info, files, tracked, bits, relPath, fi)
	for p := p0; p <= p1; p++ {
		rawStart := int64(p) * pieceLen
		rawEnd := rawStart + pieceLen
		if rawEnd > totalLength {
			rawEnd = totalLength
		}
		pieceStart := rawStart
		if pieceStart < start {
			pieceStart = start
		}
		pieceEnd := rawEnd
		if pieceEnd > end {
			pieceEnd = end
		}
		sp := pieceSpan{
			rawStart: rawStart,
			rawEnd:   rawEnd,
			start:    pieceStart,
			end:      pieceEnd,
			boundary: rawStart < start || rawEnd > end,
		}
		// A complete bit is only trusted when the file on disk covers the
		// piece's end; a truncated or missing file must not report progress.
		// A boundary piece must also verify by SHA1 or be healed below.
		if p/8 < len(bits) && bits[p/8]&(1<<uint(p%8)) != 0 && size >= pieceEnd-fi.offset {
			if !sp.boundary || boundaryOK[p] {
				sp.ok = true
			}
		}
		spans = append(spans, sp)
	}
	// Removing a neighbouring file clears their shared boundary piece in
	// pieces.bin even though this file's bytes are still on disk. The piece
	// cannot be re-verified because the neighbour's bytes are gone, so heal it
	// when this file is full size, every other piece is verified, and no
	// surviving or tracked neighbour overlaps it.
	if tracked != nil && size == length && len(spans) > 1 {
		for i := range spans {
			if spans[i].ok || !spans[i].boundary {
				continue
			}
			othersOK := true
			for j := range spans {
				if j != i && !spans[j].ok {
					othersOK = false
					break
				}
			}
			if !othersOK {
				continue
			}
			sp := &spans[i]
			if pieceSharedWithOtherFileOnDisk(hashHex, files, relPath, sp.rawStart, sp.rawEnd) {
				continue
			}
			if pieceOverlapsTrackedFile(hashHex, files, tracked, relPath, sp.rawStart, sp.rawEnd) {
				continue
			}
			sp.ok = true
		}
	}
	var downloaded int64
	complete := true
	for _, sp := range spans {
		if !sp.ok {
			complete = false
			continue
		}
		downloaded += sp.end - sp.start
	}
	if downloaded != length {
		complete = false
	}
	if complete && size != length {
		complete = false
	}
	return downloaded, complete, true
}

// downloadStorageBitmap returns a snapshot of an open download storage's piece
// completion bitmap together with its piece length.
func downloadStorageBitmap(hashHex string) ([]byte, int64, bool) {
	impl := downloadStorageForHash(hashHex)
	if impl == nil {
		return nil, 0, false
	}
	return impl.piecesSnapshot()
}

// downloadedFileStateLive prefers the bitmap of the open download storage over
// pieces.bin, so progress and completeness include verified pieces that have
// not been flushed to disk yet.
func downloadedFileStateLive(hashHex, relPath string, length int64) (int64, bool, bool) {
	if bits, pieceLen, ok := downloadStorageBitmap(hashHex); ok {
		info, files, tracked, infoOK := loadDownloadInfo(hashHex)
		if infoOK && pieceLen == info.PieceLength {
			if dl, complete, ok := downloadedFileStateFromBits(hashHex, info, files, tracked, bits, relPath, length); ok {
				return dl, complete, true
			}
		}
	}
	return downloadedFileStateFromBitmap(hashHex, relPath, length)
}

// downloadedFileState reports how many bytes of a file are already on disk and
// whether the final file is complete. When the torrent was downloaded through
// direct-to-disk storage, completeness comes from the verified piece bitmap:
// the file reaches its full size long before every piece is written, so the
// size alone would report zero-filled files as complete.
func downloadedFileState(hashHex, relPath string, length int64) (int64, bool) {
	if dl, complete, ok := downloadedFileStateLive(hashHex, relPath, length); ok {
		return dl, complete
	}
	dest, err := downloadFilePath(hashHex, relPath)
	if err != nil {
		return 0, false
	}
	if st, err := os.Stat(dest); err == nil {
		if st.Size() == length {
			return length, true
		}
		if st.Size() < length {
			return st.Size(), false
		}
	}
	if st, err := os.Stat(dest + ".part"); err == nil {
		if st.Size() > length {
			return length, false
		}
		return st.Size(), false
	}
	return 0, false
}

// IsFileDownloaded reports whether the file is fully present on disk from a
// previous or active download.
func IsFileDownloaded(hashHex string, fileID int) bool {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return false
	}
	hashHex = hash.HexString()
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return false
	}
	var fm *DownloadFileMeta
	if fileID <= 0 && len(meta.Files) == 1 {
		fm = &meta.Files[0]
	} else {
		for i := range meta.Files {
			if meta.Files[i].Id == fileID {
				fm = &meta.Files[i]
				break
			}
		}
	}
	if fm == nil {
		return false
	}
	_, complete := downloadedFileState(hashHex, fm.Path, fm.Length)
	return complete
}

// ServeDownloadedFile serves a fully downloaded file from disk with HTTP Range
// support. It returns false when the file is not completely downloaded, so the
// caller can fall back to streaming from the torrent.
func ServeDownloadedFile(hashHex string, fileID int, req *http.Request, resp http.ResponseWriter) bool {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return false
	}
	hashHex = hash.HexString()
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return false
	}
	var fm *DownloadFileMeta
	if fileID <= 0 && len(meta.Files) == 1 {
		fm = &meta.Files[0]
	} else {
		for i := range meta.Files {
			if meta.Files[i].Id == fileID {
				fm = &meta.Files[i]
				break
			}
		}
	}
	if fm == nil {
		return false
	}
	if _, complete := downloadedFileState(hashHex, fm.Path, fm.Length); !complete {
		return false
	}
	full, err := downloadFilePath(hashHex, fm.Path)
	if err != nil {
		return false
	}
	f, err := os.Open(full)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != fm.Length {
		return false
	}
	// Mark the file in use for the duration of the response so the UI knows it
	// is being watched and can confirm before deleting it.
	watchFileRef(hashHex, fm.Path)
	defer unwatchFileRef(hashHex, fm.Path)
	setStreamHeaders(resp, req, hashHex, fm.Path, meta.Created)
	http.ServeContent(resp, req, filepath.Base(full), st.ModTime(), f)
	return true
}

// AddTorrentFromDownloadMeta re-adds a torrent from the metadata saved by the
// download manager, so partially downloaded torrents can be resumed or streamed
// after a restart.
func AddTorrentFromDownloadMeta(hashHex string) *Torrent {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil
	}
	meta, err := LoadDownloadMeta(hash.HexString())
	if err != nil || meta == nil || len(meta.InfoBytes) == 0 {
		return nil
	}
	spec := &torrent.TorrentSpec{
		InfoHash:    hash,
		InfoBytes:   meta.InfoBytes,
		DisplayName: meta.Name,
		Trackers:    meta.Trackers,
	}
	tor, err := AddTorrent(spec, meta.Title, meta.Poster, "", meta.Category)
	if err != nil {
		return nil
	}
	return tor
}
