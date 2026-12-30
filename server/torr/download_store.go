package torr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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

// clearPiecesForFileOnDisk clears the completion bits of every piece that
// overlaps the file in pieces.bin. It is used when a file is removed while no
// download storage is open for the torrent.
func clearPiecesForFileOnDisk(hashHex, relPath string) []int {
	info, files, ok := loadDownloadInfo(hashHex)
	if !ok || info == nil || info.PieceLength <= 0 {
		return nil
	}
	fi, ok := files[filepath.ToSlash(relPath)]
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
		bits[p/8] &^= mask
		cleared = append(cleared, p)
	}
	if len(cleared) == 0 {
		return nil
	}
	tmp := bitsPath + ".tmp"
	if err := os.WriteFile(tmp, bits, 0o644); err != nil {
		return nil
	}
	if err := os.Rename(tmp, bitsPath); err != nil {
		return nil
	}
	return cleared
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
}

// downloadInfoCache keeps the parsed metainfo.Info per torrent.json path.
// torrent.json embeds info_bytes and is ~1.4 MB, so re-parsing it on every
// progress tick would be wasteful. Entries are invalidated by mtime and size.
var downloadInfoCache = struct {
	mu      sync.Mutex
	entries map[string]*downloadInfoCacheEntry
}{entries: make(map[string]*downloadInfoCacheEntry)}

// loadDownloadInfo returns the parsed torrent info and the per-file offsets
// keyed by slash-separated torrent path. It reports false when torrent.json is
// missing or carries no decodable info_bytes.
func loadDownloadInfo(hashHex string) (*metainfo.Info, map[string]downloadInfoFile, bool) {
	metaPath := downloadMetaPath(hashHex)
	st, err := os.Stat(metaPath)
	if err != nil {
		return nil, nil, false
	}
	downloadInfoCache.mu.Lock()
	if e := downloadInfoCache.entries[metaPath]; e != nil && e.metaMod.Equal(st.ModTime()) && e.metaSize == st.Size() {
		info, files := e.info, e.files
		downloadInfoCache.mu.Unlock()
		if info == nil {
			return nil, nil, false
		}
		return info, files, true
	}
	downloadInfoCache.mu.Unlock()

	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return nil, nil, false
	}
	var info *metainfo.Info
	var files map[string]downloadInfoFile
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
	}
	downloadInfoCache.mu.Unlock()
	if info == nil {
		return nil, nil, false
	}
	return info, files, true
}

// downloadedFileStateFromBitmap computes a file's progress from the piece
// completion bitmap written by downloadStorage. It returns ok=false when the
// torrent info or pieces.bin is unavailable, so the caller can fall back to the
// size-based check used by older reader-based downloads.
func downloadedFileStateFromBitmap(hashHex, relPath string, length int64) (int64, bool, bool) {
	info, files, ok := loadDownloadInfo(hashHex)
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
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hashHex), "pieces.bin"))
	if err != nil {
		return 0, false, false
	}
	if len(bits) != (info.NumPieces()+7)/8 {
		// A mismatched bitmap is ignored by downloadStorage as well, so every
		// piece has to be fetched again.
		return 0, false, true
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
	var downloaded int64
	complete := true
	for p := p0; p <= p1; p++ {
		pieceStart := int64(p) * pieceLen
		pieceEnd := pieceStart + pieceLen
		if pieceStart < start {
			pieceStart = start
		}
		if pieceEnd > end {
			pieceEnd = end
		}
		if p/8 >= len(bits) || bits[p/8]&(1<<uint(p%8)) == 0 {
			complete = false
			continue
		}
		// A complete bit is only trusted when the file on disk covers the
		// piece's end; a truncated or missing file must not report progress.
		if size < pieceEnd-fi.offset {
			complete = false
			continue
		}
		downloaded += pieceEnd - pieceStart
	}
	if downloaded != length {
		complete = false
	}
	if complete && size != length {
		complete = false
	}
	return downloaded, complete, true
}

// downloadedFileState reports how many bytes of a file are already on disk and
// whether the final file is complete. When the torrent was downloaded through
// direct-to-disk storage, completeness comes from the verified piece bitmap:
// the file reaches its full size long before every piece is written, so the
// size alone would report zero-filled files as complete.
func downloadedFileState(hashHex, relPath string, length int64) (int64, bool) {
	if dl, complete, ok := downloadedFileStateFromBitmap(hashHex, relPath, length); ok {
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
