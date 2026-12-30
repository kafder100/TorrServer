package torr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestApplyDownloadSelection(t *testing.T) {
	existing := []DownloadFileMeta{
		{Id: 1, Path: "Movie/complete.bin", Length: 6, Selected: true},
		{Id: 27, Path: "Movie/target.bin", Length: 6, Paused: true},
		{Id: 28, Path: "Movie/stale.bin", Length: 6, Selected: true, Paused: true},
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
		if f.Paused {
			t.Fatalf("file %d Paused = true, want false", f.Id)
		}
	}

	applyDownloadSelection(merged, nil)
	for _, f := range merged {
		if !f.Selected {
			t.Fatalf("file %d Selected = false, want true for whole-torrent start", f.Id)
		}
		if f.Paused {
			t.Fatalf("file %d Paused = true, want false for whole-torrent start", f.Id)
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

func TestPauseDownloadFile(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ad", 20)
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
		allFiles: []DownloadFileMeta{
			{Id: 1, Path: "Movie/a.bin", Length: 6},
			{Id: 2, Path: "Movie/b.bin", Length: 6},
		},
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
			{Id: 2, Path: "Movie/b.bin", Length: 6, Selected: true},
		},
		fileIDs: map[int]bool{1: true, 2: true},
		total:   12,
	}
	downloads.mu.Lock()
	downloads.tasks[hash] = task
	downloads.mu.Unlock()
	t.Cleanup(func() {
		downloads.mu.Lock()
		delete(downloads.tasks, hash)
		downloads.mu.Unlock()
	})

	st, err := PauseDownloadFile(hash, 2)
	if err != nil {
		t.Fatalf("PauseDownloadFile: %v", err)
	}
	if st == nil {
		t.Fatal("PauseDownloadFile returned nil status")
	}
	task.mu.Lock()
	if task.fileIDs[2] {
		t.Fatal("file 2 should be removed from fileIDs")
	}
	if !task.fileIDs[1] {
		t.Fatal("file 1 should remain a target")
	}
	if !task.files[1].Selected || !task.files[1].Paused {
		t.Fatalf("file 2 = %+v, want Selected=true Paused=true", task.files[1])
	}
	if task.total != 6 {
		t.Fatalf("total = %d, want 6", task.total)
	}
	task.mu.Unlock()
	if len(st.Files) != 2 || !st.Files[1].Selected || !st.Files[1].Paused {
		t.Fatalf("status files = %+v, want file 2 Selected=true Paused=true", st.Files)
	}

	saved, err := LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Files[1].Selected || !saved.Files[1].Paused {
		t.Fatalf("saved file 2 = %+v, want Selected=true Paused=true", saved.Files[1])
	}

	// Resuming the paused file goes through the normal add path.
	added, err := task.addTarget(2)
	if err != nil {
		t.Fatalf("addTarget(2): %v", err)
	}
	if !added {
		t.Fatal("addTarget returned false for an active task")
	}
	task.mu.Lock()
	if !task.fileIDs[2] {
		t.Fatal("file 2 should be a target again")
	}
	if !task.files[1].Selected || task.files[1].Paused {
		t.Fatalf("resumed file 2 = %+v, want Selected=true Paused=false", task.files[1])
	}
	if task.total != 12 {
		t.Fatalf("total = %d, want 12", task.total)
	}
	task.mu.Unlock()
	saved, err = LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Files[1].Selected || saved.Files[1].Paused {
		t.Fatalf("saved resumed file 2 = %+v, want Selected=true Paused=false", saved.Files[1])
	}
}

func TestPauseDownload(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("ae", 20)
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	task := &downloadTask{
		hash:  hash,
		meta:  meta,
		state: DownloadDownloading,
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.bin", Length: 6, Selected: true},
			{Id: 2, Path: "Movie/b.bin", Length: 6, Selected: true},
		},
		fileIDs: map[int]bool{1: true, 2: true},
		ctx:     ctx,
		cancel: func() {
			cancel()
			close(done)
		},
		done: done,
	}
	downloads.mu.Lock()
	downloads.tasks[hash] = task
	downloads.mu.Unlock()
	t.Cleanup(func() {
		downloads.mu.Lock()
		delete(downloads.tasks, hash)
		downloads.mu.Unlock()
	})

	st, err := PauseDownload(hash)
	if err != nil {
		t.Fatalf("PauseDownload: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("PauseDownload did not cancel the task context")
	}
	if st == nil || st.State != DownloadPaused {
		t.Fatalf("status = %+v, want state %q", st, DownloadPaused)
	}
	if len(st.Files) != 2 || !st.Files[0].Selected || !st.Files[1].Selected {
		t.Fatalf("status files = %+v, want both selected", st.Files)
	}
	if !st.Files[0].Paused || !st.Files[1].Paused {
		t.Fatalf("status files = %+v, want both paused", st.Files)
	}

	saved, err := LoadDownloadMeta(hash)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range saved.Files {
		if !f.Selected || !f.Paused {
			t.Fatalf("saved file %d = %+v, want Selected=true Paused=true", f.Id, f)
		}
	}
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
	// Piece 2 belongs to b.bin and is cleared. Piece 1 is shared with a.bin,
	// which is still complete on disk, so its bit must stay.
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b011 {
		t.Fatalf("pieces.bin = %08b, want 00000011", bits)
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

func TestRemoveDownloadFileClosesHandlesAcrossImpls(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("d1", 20)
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

	hashObj := metainfo.NewHashFromHex(hash)
	impls := make([]*downloadTorrentImpl, 0, 2)
	for i := 0; i < 2; i++ {
		st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
		if err != nil {
			t.Fatal(err)
		}
		impls = append(impls, st.(*downloadTorrentImpl))
	}
	t.Cleanup(func() {
		for _, impl := range impls {
			impl.Close()
		}
	})
	for _, impl := range impls {
		piece2 := impl.Piece(info.Piece(2)).(*downloadPiece)
		if _, err := piece2.WriteAt([]byte("IJKL"), 0); err != nil {
			t.Fatal(err)
		}
	}
	bFull, err := downloadFilePath(hash, "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := RemoveDownloadFile(hash, 2); err != nil {
		t.Fatalf("RemoveDownloadFile: %v", err)
	}
	if _, err := os.Stat(bFull); !os.IsNotExist(err) {
		t.Fatalf("b.bin still exists after RemoveDownloadFile: %v", err)
	}
	for i, impl := range impls {
		impl.mu.Lock()
		_, open := impl.open[bFull]
		impl.mu.Unlock()
		if open {
			t.Fatalf("impl %d still has a handle for b.bin", i)
		}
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
