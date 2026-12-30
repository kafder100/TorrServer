package torr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"server/settings"
)

// setupDownloadTestDir points the download directory at a temp folder and
// restores the globals afterwards. These tests never start a torrent client, so
// unlike initTestGlobals they can safely put the globals back.
func setupDownloadTestDir(t *testing.T) string {
	t.Helper()
	oldPath := settings.Path
	oldSets := settings.BTsets
	settings.Path = t.TempDir()
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() {
		settings.Path = oldPath
		settings.BTsets = oldSets
	})
	return settings.DownloadDir()
}

func TestSanitizeDownloadRelPath(t *testing.T) {
	if got := sanitizeDownloadRelPath("a:b*c?"); strings.ContainsAny(got, `<>:"|?*`) {
		t.Fatalf("sanitizeDownloadRelPath left invalid characters: %q", got)
	}
	for _, rel := range []string{"../evil", "a/../../b", "..", "."} {
		for _, part := range strings.Split(filepath.ToSlash(sanitizeDownloadRelPath(rel)), "/") {
			if part == ".." || part == "." {
				t.Fatalf("sanitizeDownloadRelPath(%q) kept a relative component: %q", rel, part)
			}
		}
	}
	if got := sanitizeDownloadRelPath("Movie/file.mkv"); got != filepath.FromSlash("Movie/file.mkv") {
		t.Fatalf("sanitizeDownloadRelPath changed a valid path: %q", got)
	}
}

func TestDownloadFilePathStaysInsideBase(t *testing.T) {
	base := setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	hashDir := filepath.Join(base, hash)
	for _, rel := range []string{
		"../evil",
		"a/../../b",
		"C:\\abs",
		"a:b*c?",
		"Movie/file.mkv",
		"..",
		"",
	} {
		full, err := downloadFilePath(hash, rel)
		if err != nil {
			t.Fatalf("downloadFilePath(%q): %v", rel, err)
		}
		relCheck, err := filepath.Rel(hashDir, full)
		if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			t.Fatalf("downloadFilePath(%q) = %q escapes the download directory", rel, full)
		}
	}
}

func TestDownloadedFileStateAndStatusFromMeta(t *testing.T) {
	base := setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 123,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/file.mkv", Length: 10},
			{Id: 2, Path: "Movie/other.mkv", Length: 20},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatalf("saveDownloadMeta: %v", err)
	}
	if !strings.HasPrefix(downloadMetaPath(hash), base) {
		t.Fatalf("torrent.json written outside the download directory: %q", downloadMetaPath(hash))
	}

	full, err := downloadFilePath(hash, "Movie/file.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	part, err := downloadFilePath(hash, "Movie/other.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part+".part", []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}

	if dl, complete := downloadedFileState(hash, "Movie/file.mkv", 10); dl != 10 || !complete {
		t.Fatalf("complete file: downloaded=%d complete=%v, want 10/true", dl, complete)
	}
	if dl, complete := downloadedFileState(hash, "Movie/other.mkv", 20); dl != 3 || complete {
		t.Fatalf("partial file: downloaded=%d complete=%v, want 3/false", dl, complete)
	}

	st := statusFromMeta(meta)
	if st.State != DownloadPartial {
		t.Fatalf("state %q, want %q", st.State, DownloadPartial)
	}
	if st.Total != 30 || st.Downloaded != 13 {
		t.Fatalf("total/downloaded = %d/%d, want 30/13", st.Total, st.Downloaded)
	}

	if err := os.WriteFile(part, []byte(strings.Repeat("x", 20)), 0o644); err != nil {
		t.Fatal(err)
	}
	st = statusFromMeta(meta)
	if st.State != DownloadDone {
		t.Fatalf("state %q, want %q", st.State, DownloadDone)
	}
	if st.Downloaded != 30 {
		t.Fatalf("downloaded = %d, want 30", st.Downloaded)
	}
}

func TestMergeDownloadFiles(t *testing.T) {
	existing := []DownloadFileMeta{
		{Id: 1, Path: "Movie/a.mkv", Length: 10},
		{Id: 2, Path: "Movie/b.mkv", Length: 20},
	}
	added := []DownloadFileMeta{
		{Id: 2, Path: "Movie/b.mkv", Length: 20},
		{Id: 3, Path: "Movie/c.mkv", Length: 30},
		{Id: 1, Path: "Movie/a.mkv", Length: 10},
		{Id: 3, Path: "Movie/c.mkv", Length: 30},
	}
	merged := mergeDownloadFiles(existing, added)
	if len(merged) != 3 {
		t.Fatalf("merged %d files, want 3: %+v", len(merged), merged)
	}
	want := []DownloadFileMeta{
		{Id: 1, Path: "Movie/a.mkv", Length: 10},
		{Id: 2, Path: "Movie/b.mkv", Length: 20},
		{Id: 3, Path: "Movie/c.mkv", Length: 30},
	}
	for i := range want {
		if merged[i] != want[i] {
			t.Fatalf("merged[%d] = %+v, want %+v", i, merged[i], want[i])
		}
	}
	if got := mergeDownloadFiles(nil, added); len(got) != 3 {
		t.Fatalf("merge with empty existing = %d files, want 3", len(got))
	}
}

func TestIsFileDownloaded(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 123,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/file.mkv", Length: 10},
			{Id: 2, Path: "Movie/other.mkv", Length: 20},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatalf("saveDownloadMeta: %v", err)
	}
	full, err := downloadFilePath(hash, "Movie/file.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsFileDownloaded(hash, 1) {
		t.Fatal("IsFileDownloaded = false for a complete file")
	}
	if IsFileDownloaded(hash, 2) {
		t.Fatal("IsFileDownloaded = true for a missing file")
	}
	if IsFileDownloaded(strings.Repeat("cd", 20), 1) {
		t.Fatal("IsFileDownloaded = true for an unknown hash")
	}

	if err := os.WriteFile(full, []byte("0123"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsFileDownloaded(hash, 1) {
		t.Fatal("IsFileDownloaded = true for an incomplete file")
	}
}

func TestServeDownloadedFileRange(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	content := []byte("0123456789")
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 123,
		Files:   []DownloadFileMeta{{Id: 1, Path: "Movie/file.mkv", Length: int64(len(content))}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatalf("saveDownloadMeta: %v", err)
	}
	full, err := downloadFilePath(hash, "Movie/file.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/play/"+hash+"/1", nil)
	req.Header.Set("Range", "bytes=2-5")
	resp := httptest.NewRecorder()
	if !ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile returned false for a complete file")
	}
	if resp.Code != http.StatusPartialContent {
		t.Fatalf("status %d, want %d", resp.Code, http.StatusPartialContent)
	}
	if got := resp.Body.String(); got != "2345" {
		t.Fatalf("body %q, want %q", got, "2345")
	}

	req = httptest.NewRequest(http.MethodGet, "/play/"+hash+"/1", nil)
	resp = httptest.NewRecorder()
	if !ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile returned false for a complete file")
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("status %d, want %d", resp.Code, http.StatusOK)
	}
	if got := resp.Body.String(); got != string(content) {
		t.Fatalf("body %q, want %q", got, content)
	}

	// An incomplete file must fall back to the swarm instead of serving a short body.
	if err := os.WriteFile(full, content[:4], 0o644); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/play/"+hash+"/1", nil)
	resp = httptest.NewRecorder()
	if ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile served an incomplete file")
	}
}
