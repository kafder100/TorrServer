package torr

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"server/settings"

	"github.com/anacrolix/torrent"
)

// DownloadFileMeta describes one file of a torrent saved by the download manager.
type DownloadFileMeta struct {
	Id     int    `json:"id"`
	Path   string `json:"path"`
	Length int64  `json:"length"`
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

// downloadedFileState reports how many bytes of a file are already on disk and
// whether the final file is complete.
func downloadedFileState(hashHex, relPath string, length int64) (int64, bool) {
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
