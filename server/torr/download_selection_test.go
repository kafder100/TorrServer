package torr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
)

func TestApplyDownloadSelection(t *testing.T) {
	existing := []DownloadFileMeta{
		{Id: 1, Path: "Movie/complete.bin", Length: 6, Selected: true},
		{Id: 27, Path: "Movie/target.bin", Length: 6},
		{Id: 28, Path: "Movie/stale.bin", Length: 6, Selected: true},
	}
	all := []DownloadFileMeta{
		{Id: 1, Path: "Movie/complete.bin", Length: 6},
		{Id: 27, Path: "Movie/target.bin", Length: 6},
		{Id: 28, Path: "Movie/stale.bin", Length: 6},
	}
	merged := mergeDownloadFiles(existing, all)
	applyDownloadSelection(merged, map[int]bool{27: true})
	for _, f := range merged {
		want := f.Id == 27
		if f.Selected != want {
			t.Fatalf("file %d Selected = %v, want %v", f.Id, f.Selected, want)
		}
	}

	applyDownloadSelection(merged, nil)
	for _, f := range merged {
		if !f.Selected {
			t.Fatalf("file %d Selected = false, want true for whole-torrent start", f.Id)
		}
	}
}

func TestAddTargetParallel(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ac", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 1,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	task := &downloadTask{
		hash:  hash,
		meta:  meta,
		state: DownloadDownloading,
		allFiles: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6},
			{Id: 2, Path: "Movie/b.bin", Length: 10},
		},
		files:   []DownloadFileStatus{{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true}},
		fileIDs: map[int]bool{1: true},
		total:   6,
	}
	downloads.mu.Lock()
	downloads.tasks[hash] = task
	downloads.mu.Unlock()
	t.Cleanup(func() {
		downloads.mu.Lock()
		delete(downloads.tasks, hash)
		downloads.mu.Unlock()
	})

	added, err := task.addTarget(2)
	if err != nil {
		t.Fatalf("addTarget: %v", err)
	}
	if !added {
		t.Fatal("addTarget returned false for an active task")
	}
	task.mu.Lock()
	if !task.fileIDs[1] || !task.fileIDs[2] {
		t.Fatalf("fileIDs = %v, want both 1 and 2 as targets", task.fileIDs)
	}
	if len(task.files) != 2 {
		t.Fatalf("files = %+v, want both files", task.files)
	}
	for _, f := range task.files {
		if !f.Selected {
			t.Fatalf("file %d Selected = false, want true", f.Id)
		}
	}
	if task.total != 16 {
		t.Fatalf("total = %d, want 16", task.total)
	}
	task.mu.Unlock()

	saved, err := LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Files) != 2 {
		t.Fatalf("saved meta files = %+v, want 2 entries", saved.Files)
	}
	for _, f := range saved.Files {
		if !f.Selected {
			t.Fatalf("saved file %d Selected = false, want true", f.Id)
		}
	}
}

func TestStopDownloadFile(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 1,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
			{Id: 2, Path: "Movie/b.bin", Length: 6, Selected: true},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	task := &downloadTask{
		hash:  hash,
		meta:  meta,
		state: DownloadDownloading,
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
			{Id: 2, Path: "Movie/b.bin", Length: 6, Selected: true},
		},
		fileIDs: map[int]bool{1: true, 2: true},
	}
	downloads.mu.Lock()
	downloads.tasks[hash] = task
	downloads.mu.Unlock()
	t.Cleanup(func() {
		downloads.mu.Lock()
		delete(downloads.tasks, hash)
		downloads.mu.Unlock()
	})

	st, err := StopDownloadFile(hash, 2)
	if err != nil {
		t.Fatalf("StopDownloadFile: %v", err)
	}
	if st == nil {
		t.Fatal("StopDownloadFile returned nil status")
	}
	task.mu.Lock()
	if task.fileIDs[2] {
		t.Fatal("file 2 should be removed from fileIDs")
	}
	if !task.fileIDs[1] {
		t.Fatal("file 1 should remain a target")
	}
	if task.files[1].Selected {
		t.Fatal("file 2 should be unselected in task files")
	}
	task.mu.Unlock()

	saved, err := LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Files[1].Selected {
		t.Fatal("file 2 should be unselected in saved meta")
	}
	if !saved.Files[0].Selected {
		t.Fatal("file 1 should stay selected in saved meta")
	}

	// Stopping the last target leaves an empty target set.
	if _, err := StopDownloadFile(hash, 1); err != nil {
		t.Fatalf("StopDownloadFile last: %v", err)
	}
	task.mu.Lock()
	if len(task.fileIDs) != 0 {
		t.Fatalf("fileIDs = %v, want empty", task.fileIDs)
	}
	task.mu.Unlock()
}

func TestRemoveDownloadFile(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ab", 20)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
			{Id: 2, Path: "Movie/b.bin", Length: 6, Selected: true},
		},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})

	st, err := RemoveDownloadFile(hash, 2)
	if err != nil {
		t.Fatalf("RemoveDownloadFile: %v", err)
	}
	if st == nil {
		t.Fatal("RemoveDownloadFile returned nil status with one file left")
	}
	if len(st.Files) != 1 || st.Files[0].Id != 1 {
		t.Fatalf("remaining files = %+v, want only file 1", st.Files)
	}
	bFull, err := downloadFilePath(hash, "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bFull); !os.IsNotExist(err) {
		t.Fatalf("b.bin still exists: %v", err)
	}
	// Pieces 1 and 2 overlap b.bin and must be cleared; piece 0 stays.
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b001 {
		t.Fatalf("pieces.bin = %08b, want 00000001", bits)
	}
	saved, err := LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Files) != 1 || saved.Files[0].Id != 1 {
		t.Fatalf("saved meta files = %+v, want only file 1", saved.Files)
	}

	// Removing the last file deletes the whole download directory.
	st, err = RemoveDownloadFile(hash, 1)
	if err != nil {
		t.Fatalf("RemoveDownloadFile last: %v", err)
	}
	if st != nil {
		t.Fatalf("RemoveDownloadFile last returned %+v, want nil", st)
	}
	if _, err := os.Stat(downloadDirForHash(hash)); !os.IsNotExist(err) {
		t.Fatalf("download dir still exists: %v", err)
	}
}

func TestRemoveDownloadFileWithRetry(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("cd", 20)

	writeTestFullFile(t, hash, "Movie/a.bin", 4)
	if err := removeDownloadFileWithRetry(hash, "Movie/a.bin"); err != nil {
		t.Fatalf("removeDownloadFileWithRetry: %v", err)
	}
	full, err := downloadFilePath(hash, "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}

	if err := removeDownloadFileWithRetry(hash, "Movie/missing.bin"); err != nil {
		t.Fatalf("removeDownloadFileWithRetry missing: %v", err)
	}
}

func TestRemoveDownloadFileWithRetryTransient(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ce", 20)
	writeTestFullFile(t, hash, "Movie/a.bin", 4)
	full, err := downloadFilePath(hash, "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	oldFn, oldAttempts, oldDelay := downloadRemoveFileFn, downloadRemoveAttempts, downloadRemoveRetryDelay
	t.Cleanup(func() {
		downloadRemoveFileFn, downloadRemoveAttempts, downloadRemoveRetryDelay = oldFn, oldAttempts, oldDelay
	})
	var calls int32
	downloadRemoveFileFn = func(path string) error {
		if atomic.AddInt32(&calls, 1) < 3 {
			return errors.New("sharing violation")
		}
		return os.Remove(path)
	}
	downloadRemoveAttempts = 4
	downloadRemoveRetryDelay = time.Millisecond

	if err := removeDownloadFileWithRetry(hash, "Movie/a.bin"); err != nil {
		t.Fatalf("removeDownloadFileWithRetry: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("remove calls = %d, want 3", got)
	}
	if _, err := os.Stat(full); !os.IsNotExist(err) {
		t.Fatalf("file still exists: %v", err)
	}
}

func TestRemoveDownloadFileWithRetryBackground(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("cf", 20)
	writeTestFullFile(t, hash, "Movie/a.bin", 4)
	full, err := downloadFilePath(hash, "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	oldFn := downloadRemoveFileFn
	oldAttempts, oldDelay := downloadRemoveAttempts, downloadRemoveRetryDelay
	oldInterval, oldTimeout := downloadRemoveBgInterval, downloadRemoveBgTimeout
	t.Cleanup(func() {
		waitDownloadRemoveIdle(t)
		downloadRemoveFileFn = oldFn
		downloadRemoveAttempts, downloadRemoveRetryDelay = oldAttempts, oldDelay
		downloadRemoveBgInterval, downloadRemoveBgTimeout = oldInterval, oldTimeout
	})
	var allowRemove int32
	downloadRemoveFileFn = func(path string) error {
		if atomic.LoadInt32(&allowRemove) == 0 {
			return errors.New("sharing violation")
		}
		return os.Remove(path)
	}
	downloadRemoveAttempts = 2
	downloadRemoveRetryDelay = time.Millisecond
	downloadRemoveBgInterval = 5 * time.Millisecond
	downloadRemoveBgTimeout = 2 * time.Second

	if err := removeDownloadFileWithRetry(hash, "Movie/a.bin"); err == nil {
		t.Fatal("expected persistent failure before background retry")
	}
	if err := removeDownloadFileWithRetry(hash, "Movie/a.bin"); err == nil {
		t.Fatal("expected persistent failure before background retry")
	}
	downloadRemovePending.Lock()
	pending := len(downloadRemovePending.m)
	downloadRemovePending.Unlock()
	if pending > 1 {
		t.Fatalf("pending retry entries = %d, want at most 1", pending)
	}
	atomic.StoreInt32(&allowRemove, 1)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(full); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background retry did not remove the file")
		}
		time.Sleep(time.Millisecond)
	}
	waitDownloadRemoveIdle(t)
}

// waitDownloadRemoveIdle waits until scheduled background removals finish so
// tests do not restore package vars while a retry goroutine still uses them.
func waitDownloadRemoveIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		downloadRemovePending.Lock()
		pending := len(downloadRemovePending.m)
		downloadRemovePending.Unlock()
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("background remove retry did not stop")
		}
		time.Sleep(time.Millisecond)
	}
}
