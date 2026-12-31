package torr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"server/settings"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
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

func TestMergeDownloadFilesPreservesSelected(t *testing.T) {
	existing := []DownloadFileMeta{
		{Id: 1, Path: "Movie/a.mkv", Length: 10, Selected: true},
		{Id: 2, Path: "Movie/b.mkv", Length: 20, Selected: false},
	}
	added := []DownloadFileMeta{
		{Id: 1, Path: "Movie/a.mkv", Length: 10, Selected: false},
		{Id: 2, Path: "Movie/b.mkv", Length: 20, Selected: true},
		{Id: 3, Path: "Movie/c.mkv", Length: 30, Selected: true},
	}
	merged := mergeDownloadFiles(existing, added)
	if len(merged) != 3 {
		t.Fatalf("merged %d files, want 3", len(merged))
	}
	if !merged[0].Selected {
		t.Fatal("existing selected file lost its flag")
	}
	if merged[1].Selected {
		t.Fatal("existing unselected file was overwritten by added")
	}
	if !merged[2].Selected {
		t.Fatal("new file did not keep its selected flag")
	}
}

func TestStatusFromMetaPaused(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 1,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.mkv", Length: 10, Selected: true},
			{Id: 2, Path: "Movie/b.mkv", Length: 20, Selected: false},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}

	// Both files incomplete, file 1 selected -> paused.
	st := statusFromMeta(meta)
	if st.State != DownloadPaused {
		t.Fatalf("state %q, want %q", st.State, DownloadPaused)
	}
	if len(st.Files) != 2 || !st.Files[0].Selected || st.Files[1].Selected {
		t.Fatalf("selected flags not propagated: %+v", st.Files)
	}

	// No selected incomplete file -> partial.
	meta.Files[0].Selected = false
	st = statusFromMeta(meta)
	if st.State != DownloadPartial {
		t.Fatalf("state %q, want %q", st.State, DownloadPartial)
	}

	// All files complete -> done, even with selected flags set.
	meta.Files[0].Selected = true
	writeTestFullFile(t, hash, "Movie/a.mkv", 10)
	writeTestFullFile(t, hash, "Movie/b.mkv", 20)
	st = statusFromMeta(meta)
	if st.State != DownloadDone {
		t.Fatalf("state %q, want %q", st.State, DownloadDone)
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

// writeTestPieces writes the piece completion bitmap for a direct-to-disk
// download.
func writeTestPieces(t *testing.T, hash string, bits []byte) {
	t.Helper()
	dir := downloadDirForHash(hash)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pieces.bin"), bits, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeTestFullFile creates a zero-filled file of the given size at the
// torrent-relative path, mimicking direct-to-disk storage that extends the file
// before all pieces are written.
func writeTestFullFile(t *testing.T, hash, rel string, size int64) {
	t.Helper()
	full, err := downloadFilePath(hash, rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadedFileStateUsesBitmap(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   123,
		InfoBytes: infoBytes,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6},
			{Id: 2, Path: "Movie/b.bin", Length: 6},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatalf("saveDownloadMeta: %v", err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)

	// Only piece 0 (a.bin[0:4]) is complete; both files are full size on disk.
	writeTestPieces(t, hash, []byte{0b001})
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 4 || complete {
		t.Fatalf("a.bin with piece 0 only: downloaded=%d complete=%v, want 4/false", dl, complete)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 0 || complete {
		t.Fatalf("b.bin with piece 0 only: downloaded=%d complete=%v, want 0/false", dl, complete)
	}

	// Pieces 0 and 2 complete: a.bin has 4 bytes, b.bin has 4 bytes (piece 2).
	writeTestPieces(t, hash, []byte{0b101})
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 4 || complete {
		t.Fatalf("a.bin with pieces 0,2: downloaded=%d complete=%v, want 4/false", dl, complete)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 4 || complete {
		t.Fatalf("b.bin with pieces 0,2: downloaded=%d complete=%v, want 4/false", dl, complete)
	}

	// All pieces complete: both files are complete.
	writeTestPieces(t, hash, []byte{0b111})
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 6 || !complete {
		t.Fatalf("a.bin with all pieces: downloaded=%d complete=%v, want 6/true", dl, complete)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("b.bin with all pieces: downloaded=%d complete=%v, want 6/true", dl, complete)
	}
}

func TestServeDownloadedFileRejectsIncompleteBitmap(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   123,
		InfoBytes: infoBytes,
		Files:     []DownloadFileMeta{{Id: 1, Path: "Movie/a.bin", Length: 6}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatalf("saveDownloadMeta: %v", err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	// b.bin must exist on disk so its absent piece 1 is genuinely incomplete
	// rather than the boundary left behind by a removed neighbour.
	writeTestFullFile(t, hash, "Movie/b.bin", 6)

	// Full-size file on disk, but piece 1 (a.bin[4:6]) is not complete.
	writeTestPieces(t, hash, []byte{0b001})
	req := httptest.NewRequest(http.MethodGet, "/play/"+hash+"/1", nil)
	resp := httptest.NewRecorder()
	if ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile served a file with an incomplete piece bitmap")
	}
	if resp.Body.Len() != 0 {
		t.Fatalf("ServeDownloadedFile wrote %d bytes for an incomplete file", resp.Body.Len())
	}

	// Once every piece is complete the file is served from disk.
	writeTestPieces(t, hash, []byte{0b111})
	req = httptest.NewRequest(http.MethodGet, "/play/"+hash+"/1", nil)
	resp = httptest.NewRecorder()
	if !ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile returned false for a complete bitmap")
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("status %d, want %d", resp.Code, http.StatusOK)
	}
}

func TestDownloadedFileStateHealsRemovedNeighbourBoundary(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("9d", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	// a.bin was removed, so only b.bin is tracked and on disk.
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files:     []DownloadFileMeta{{Id: 2, Path: "Movie/b.bin", Length: 6}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/b.bin", 6)

	// Piece 2 is complete, piece 1 is the shared boundary cleared on removal.
	writeTestPieces(t, hash, []byte{0b100})
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("b.bin with shared boundary cleared: downloaded=%d complete=%v, want 6/true", dl, complete)
	}

	// An interior piece missing must still report incomplete.
	writeTestPieces(t, hash, []byte{0b010})
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 2 || complete {
		t.Fatalf("b.bin with interior piece missing: downloaded=%d complete=%v, want 2/false", dl, complete)
	}
}

func TestDownloadedFileStateKeepsBoundaryForLiveNeighbour(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("9e", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6},
			{Id: 2, Path: "Movie/b.bin", Length: 6},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	writeTestPieces(t, hash, []byte{0b100})

	// a.bin is tracked but has no bytes on disk yet, so it can never supply
	// its slice of piece 1; the boundary must not block b.bin forever.
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("b.bin with missing tracked neighbour: downloaded=%d complete=%v, want 6/true", dl, complete)
	}

	// Once the neighbour exists on disk its bytes may still be written, so the
	// boundary piece must not be healed for b.bin.
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 4 || complete {
		t.Fatalf("b.bin with neighbour on disk: downloaded=%d complete=%v, want 4/false", dl, complete)
	}
}

func TestDownloadedFileStateShortLastPieceNotHealed(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("a0", 20)
	// The final piece of the torrent is shorter than PieceLength. Its raw
	// piece range extends past the file end but it is not shared with a
	// neighbour, so it must not be healed as a boundary piece.
	info := &metainfo.Info{
		Name:        "Movie",
		PieceLength: 4,
		Files:       []metainfo.FileInfo{{Length: 10, Path: []string{"a.bin"}}},
		Pieces:      make([]byte, 3*20),
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files:     []DownloadFileMeta{{Id: 1, Path: "Movie/a.bin", Length: 10}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 10)
	writeTestPieces(t, hash, []byte{0b011})
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 10); dl != 8 || complete {
		t.Fatalf("a.bin with final piece missing: downloaded=%d complete=%v, want 8/false", dl, complete)
	}
}

func TestClearPiecesForFileOnDiskKeepsSharedBoundary(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("9f", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("bencode.Marshal: %v", err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6},
			{Id: 2, Path: "Movie/b.bin", Length: 6},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})

	cleared := clearPiecesForFileOnDisk(hash, "Movie/a.bin")
	if len(cleared) != 1 || cleared[0] != 0 {
		t.Fatalf("clearPiecesForFileOnDisk cleared %v, want [0]", cleared)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b110 {
		t.Fatalf("pieces.bin after clearing a.bin = %08b, want 110", bits)
	}

	// With b.bin gone too the shared boundary piece has no surviving owner.
	bFull, err := downloadFilePath(hash, "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bFull); err != nil {
		t.Fatal(err)
	}
	cleared = clearPiecesForFileOnDisk(hash, "Movie/a.bin")
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Fatalf("clearPiecesForFileOnDisk with neighbour gone cleared %v, want [1]", cleared)
	}
	bits, err = os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b100 {
		t.Fatalf("pieces.bin after neighbour removal = %08b, want 100", bits)
	}
}

func TestClearNewFileBoundaryPiecesClearsSharedPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("5d", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	// a.bin was downloaded earlier; its download completed the shared boundary
	// piece 1 while b.bin was not tracked yet, so b.bin's slice was not written.
	saveSyncTestMeta(t, hash, info, DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6})
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)

	cleared := clearNewFileBoundaryPieces(hash, []string{"Movie/b.bin"}, trackedPathsFromFiles([]DownloadFileMeta{
		{Id: 1, Path: "Movie/a.bin", Length: 6},
		{Id: 2, Path: "Movie/b.bin", Length: 6},
	}))
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Fatalf("clearNewFileBoundaryPieces = %v, want [1]", cleared)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b101 {
		t.Fatalf("pieces.bin after clearing shared boundary = %08b, want 00000101", bits)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 4 || complete {
		t.Fatalf("b.bin after clearing shared boundary: downloaded=%d complete=%v, want 4/false", dl, complete)
	}
}

func TestClearNewFileBoundaryPiecesUpdatesLiveImpl(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("5e", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})
	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("piece 1 should be complete before clearing")
	}
	cleared := clearNewFileBoundaryPieces(hash, []string{"Movie/b.bin"}, map[string]bool{
		"Movie/a.bin": true,
		"Movie/b.bin": true,
	})
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Fatalf("clearNewFileBoundaryPieces = %v, want [1]", cleared)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("live storage still reports the cleared boundary piece complete")
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b101 {
		t.Fatalf("pieces.bin after live clear = %08b, want 00000101", bits)
	}
}
