package torr

import (
	"sort"
	"testing"
	"time"
)

func resetWatchedFiles() {
	watchedFiles.mu.Lock()
	watchedFiles.counts = make(map[string]int)
	watchedFiles.mu.Unlock()
}

func TestWatchFileRefCount(t *testing.T) {
	resetWatchedFiles()
	t.Cleanup(resetWatchedFiles)

	hash := "aa"
	path := "Movie/a.bin"
	if !watchFileRef(hash, path) {
		t.Fatal("first watch should report a new reader")
	}
	if watchFileRef(hash, path) {
		t.Fatal("second watch should not report a new reader")
	}
	if got := watchedPaths(hash); len(got) != 1 || got[0] != path {
		t.Fatalf("watchedPaths = %v, want [%s]", got, path)
	}
	if unwatchFileRef(hash, path) {
		t.Fatal("first unwatch should not report the last reader")
	}
	if got := watchedPaths(hash); len(got) != 1 || got[0] != path {
		t.Fatalf("watchedPaths after one close = %v, want [%s]", got, path)
	}
	if !unwatchFileRef(hash, path) {
		t.Fatal("second unwatch should report the last reader")
	}
	if got := watchedPaths(hash); len(got) != 0 {
		t.Fatalf("watchedPaths after last close = %v, want empty", got)
	}
}

func TestWatchedPathsIsolateHashes(t *testing.T) {
	resetWatchedFiles()
	t.Cleanup(resetWatchedFiles)

	watchFileRef("ab", "Movie/a.bin")
	watchFileRef("abc", "Movie/a.bin")
	watchFileRef("ab", "Movie/b.bin")

	got := watchedPaths("ab")
	sort.Strings(got)
	want := []string{"Movie/a.bin", "Movie/b.bin"}
	if len(got) != len(want) {
		t.Fatalf("watchedPaths(ab) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("watchedPaths(ab) = %v, want %v", got, want)
		}
	}
	if got := watchedPaths("abc"); len(got) != 1 || got[0] != "Movie/a.bin" {
		t.Fatalf("watchedPaths(abc) = %v, want [Movie/a.bin]", got)
	}
}

func TestDownloadTaskIsTargetPath(t *testing.T) {
	task := &downloadTask{
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.bin"},
			{Id: 2, Path: "Movie/b.bin"},
		},
		fileIDs: map[int]bool{1: true},
	}
	if !task.isTargetPath("Movie/a.bin") {
		t.Fatal("file 1 should be a target")
	}
	if task.isTargetPath("Movie/b.bin") {
		t.Fatal("file 2 should not be a target")
	}
	if task.isTargetPath("Movie/missing.bin") {
		t.Fatal("unknown path should not be a target")
	}

	task.fileIDs = nil
	if !task.isTargetPath("Movie/b.bin") {
		t.Fatal("with fileIDs nil every file should be a target")
	}

	task.fileIDs = map[int]bool{}
	if task.isTargetPath("Movie/a.bin") {
		t.Fatal("with empty fileIDs no file should be a target")
	}
}

func TestNextSpeed(t *testing.T) {
	speed, last, haveLast := nextSpeed(1000, 0, false)
	if speed != 0 || last != 1000 || !haveLast {
		t.Fatalf("first sample = (%v, %d, %v), want (0, 1000, true)", speed, last, haveLast)
	}
	speed, last, haveLast = nextSpeed(1500, last, haveLast)
	if speed != 500 || last != 1500 || !haveLast {
		t.Fatalf("second sample = (%v, %d, %v), want (500, 1500, true)", speed, last, haveLast)
	}
	// A counter reset must not produce a negative speed.
	speed, last, haveLast = nextSpeed(100, last, haveLast)
	if speed != 0 || last != 100 || !haveLast {
		t.Fatalf("reset sample = (%v, %d, %v), want (0, 100, true)", speed, last, haveLast)
	}
}

func TestSpeedLoopNilTorrent(t *testing.T) {
	task := &downloadTask{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		task.speedLoop(stop)
		close(done)
	}()

	time.Sleep(1100 * time.Millisecond)
	task.mu.Lock()
	speed := task.speed
	task.mu.Unlock()
	if speed != 0 {
		t.Fatalf("speed with nil torrent = %v, want 0", speed)
	}

	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("speedLoop did not stop after stop was closed")
	}
}
