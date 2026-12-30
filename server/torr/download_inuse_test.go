package torr

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStatusFromMetaInUse(t *testing.T) {
	setupDownloadTestDir(t)
	resetWatchedFiles()
	t.Cleanup(resetWatchedFiles)

	hash := strings.Repeat("ab", 20)
	meta := &DownloadMeta{
		Hash: hash,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.mkv", Length: 10},
			{Id: 2, Path: "Movie/b.mkv", Length: 20},
		},
	}

	watchFileRef(hash, "Movie/a.mkv")
	st := statusFromMeta(meta)
	if len(st.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(st.Files))
	}
	if !st.Files[0].InUse {
		t.Fatal("watched file should be reported in use")
	}
	if st.Files[1].InUse {
		t.Fatal("unwatched file should not be reported in use")
	}

	unwatchFileRef(hash, "Movie/a.mkv")
	st = statusFromMeta(meta)
	if st.Files[0].InUse {
		t.Fatal("file should not be in use after the last reader closed")
	}
}

func TestDownloadTaskStatusInUse(t *testing.T) {
	setupDownloadTestDir(t)
	resetWatchedFiles()
	t.Cleanup(resetWatchedFiles)

	hash := strings.Repeat("cd", 20)
	task := &downloadTask{
		hash:  hash,
		state: DownloadDone,
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.mkv"},
			{Id: 2, Path: "Movie/b.mkv"},
		},
	}

	watchFileRef(hash, "Movie/b.mkv")
	st := task.Status()
	if st.Files[0].InUse {
		t.Fatal("unwatched file should not be reported in use")
	}
	if !st.Files[1].InUse {
		t.Fatal("watched file should be reported in use")
	}

	unwatchFileRef(hash, "Movie/b.mkv")
	st = task.Status()
	if st.Files[1].InUse {
		t.Fatal("file should not be in use after the last reader closed")
	}
}

// inUseCheckingWriter records whether the file is watched while the body is
// being written, which is the window ServeDownloadedFile serves it.
type inUseCheckingWriter struct {
	*httptest.ResponseRecorder
	hash       string
	path       string
	sawInUse   bool
	wroteBytes bool
}

func (w *inUseCheckingWriter) Write(p []byte) (int, error) {
	w.wroteBytes = true
	if isWatchedPath(w.hash, w.path) {
		w.sawInUse = true
	}
	return w.ResponseRecorder.Write(p)
}

func TestServeDownloadedFileMarksInUse(t *testing.T) {
	setupDownloadTestDir(t)
	resetWatchedFiles()
	t.Cleanup(resetWatchedFiles)

	hash := strings.Repeat("ef", 20)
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
	resp := &inUseCheckingWriter{
		ResponseRecorder: httptest.NewRecorder(),
		hash:             hash,
		path:             "Movie/file.mkv",
	}
	if !ServeDownloadedFile(hash, 1, req, resp) {
		t.Fatal("ServeDownloadedFile returned false for a complete file")
	}
	if !resp.wroteBytes {
		t.Fatal("response body was not written")
	}
	if !resp.sawInUse {
		t.Fatal("file was not marked in use while the response was written")
	}
	if isWatchedPath(hash, "Movie/file.mkv") {
		t.Fatal("file stayed in use after ServeDownloadedFile returned")
	}
}
