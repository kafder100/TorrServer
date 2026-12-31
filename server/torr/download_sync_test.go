package torr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// newDownloadSyncTorrent opens a download-storage torrent for info and returns
// it with its hex hash. The torrent has no peers and never verifies piece
// hashes, which lets tests drive piece completion directly.
func newDownloadSyncTorrent(t *testing.T, info *metainfo.Info) (*torrent.Torrent, string) {
	t.Helper()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = &downloadStorage{}
	cfg.DataDir = t.TempDir()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.DisableUTP = true
	cfg.DisableIPv6 = true
	cfg.NoDefaultPortForwarding = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	tor, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: infoBytes})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-tor.GotInfo():
	case <-time.After(5 * time.Second):
		t.Fatal("torrent info timeout")
	}
	return tor, tor.InfoHash().HexString()
}

func findTorrentFile(t *testing.T, tor *torrent.Torrent, path string) *torrent.File {
	t.Helper()
	for _, f := range tor.Files() {
		if filepath.ToSlash(f.Path()) == path {
			return f
		}
	}
	t.Fatalf("torrent file %q not found", path)
	return nil
}

func saveSyncTestMeta(t *testing.T, hash string, info *metainfo.Info, files ...DownloadFileMeta) {
	t.Helper()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      info.BestName(),
		Created:   1,
		InfoBytes: infoBytes,
		Files:     files,
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
}

func TestSyncTargetFilePiecesHealsUntrackedBoundary(t *testing.T) {
	setupDownloadTestDir(t)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	hash := metainfo.MetaInfo{InfoBytes: infoBytes}.HashInfoBytes().HexString()
	// Only a.bin is tracked; b.bin's bytes are never written.
	saveSyncTestMeta(t, hash, info, DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6})
	writeTestFullFile(t, hash, "Movie/a.bin", 6)

	tor, gotHash := newDownloadSyncTorrent(t, info)
	if gotHash != hash {
		t.Fatalf("torrent hash = %s, want %s", gotHash, hash)
	}
	aFile := findTorrentFile(t, tor, "Movie/a.bin")
	impl := downloadStorageForHash(hash)
	if impl == nil {
		t.Fatal("download storage is not open for the torrent")
	}

	// Complete piece 0 after the torrent opened, as a live download does.
	if err := impl.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	tor.Piece(0).UpdateCompletion()
	if got := fileDownloaded(aFile); got != 4 {
		t.Fatalf("fileDownloaded before heal = %d, want 4", got)
	}

	syncTargetFilePieces(tor, hash, aFile, "Movie/a.bin")

	if got := fileDownloaded(aFile); got != 6 {
		t.Fatalf("fileDownloaded after sync = %d, want 6", got)
	}
	for i, ps := range aFile.State() {
		if !ps.Complete {
			t.Fatalf("piece %d is still incomplete after sync", i)
		}
	}
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState after sync = %d/%v, want 6/true", dl, complete)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0]&0b011 != 0b011 {
		t.Fatalf("pieces.bin = %08b, want pieces 0 and 1 complete", bits)
	}
}

func TestSyncTargetFilePiecesRefetchesClearedPiece(t *testing.T) {
	setupDownloadTestDir(t)
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	hash := metainfo.MetaInfo{InfoBytes: infoBytes}.HashInfoBytes().HexString()
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})

	tor, gotHash := newDownloadSyncTorrent(t, info)
	if gotHash != hash {
		t.Fatalf("torrent hash = %s, want %s", gotHash, hash)
	}
	aFile := findTorrentFile(t, tor, "Movie/a.bin")
	if got := fileDownloaded(aFile); got != 6 {
		t.Fatalf("fileDownloaded before clear = %d, want 6", got)
	}

	// Simulate a piece cleared in storage after the torrent cached it complete.
	impl := downloadStorageForHash(hash)
	if impl == nil {
		t.Fatal("download storage is not open for the torrent")
	}
	if err := impl.Piece(info.Piece(0)).MarkNotComplete(); err != nil {
		t.Fatal(err)
	}

	// Sync must notice the storage loss and make the torrent request the piece
	// again instead of trusting its stale cache. It also restores the target
	// file's priority so the piece is actually scheduled.
	aFile.SetPriority(torrent.PiecePriorityNone)
	syncTargetFilePieces(tor, hash, aFile, "Movie/a.bin")

	states := aFile.State()
	if states[0].Complete {
		t.Fatal("piece 0 is still complete in the torrent cache after sync")
	}
	if states[0].Priority != torrent.PiecePriorityNormal {
		t.Fatalf("piece 0 priority = %v, want Normal", states[0].Priority)
	}
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 2 || complete {
		t.Fatalf("downloadedFileState = %d/%v, want 2/false", dl, complete)
	}
	if done, complete := downloadTaskFileProgress(6, 2, 0, false, true); done != 2 || complete {
		t.Fatalf("downloadTaskFileProgress = %d/%v, want 2/false", done, complete)
	}
}

func TestDownloadTaskFileProgressNeverFullWhileIncomplete(t *testing.T) {
	cases := []struct {
		name     string
		length   int64
		verified int64
		written  int64
		complete bool
		isTarget bool
		done     int64
	}{
		{"complete", 100, 100, 0, true, true, 100},
		{"written overcount capped", 100, 40, 80, false, true, 99},
		{"verified full but incomplete", 100, 100, 0, false, true, 99},
		{"non-target ignores written", 100, 50, 60, false, false, 50},
		{"zero length", 0, 0, 0, false, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			done, complete := downloadTaskFileProgress(tc.length, tc.verified, tc.written, tc.complete, tc.isTarget)
			if done != tc.done || complete != tc.complete {
				t.Fatalf("downloadTaskFileProgress = %d/%v, want %d/%v", done, complete, tc.done, tc.complete)
			}
			if !complete && tc.length > 0 && done >= tc.length {
				t.Fatalf("incomplete file reported %d/%d bytes", done, tc.length)
			}
		})
	}
}

func TestDownloadTaskStatusPercentBelowFullWhileIncomplete(t *testing.T) {
	length := int64(1000)
	task := &downloadTask{
		hash:  strings.Repeat("ab", 20),
		state: DownloadDownloading,
		total: length,
		files: []DownloadFileStatus{
			{Id: 1, Path: "Movie/a.bin", Length: length, Selected: true},
		},
	}
	done, complete := downloadTaskFileProgress(length, 900, 500, false, true)
	task.mu.Lock()
	task.files[0].Downloaded = done
	task.files[0].Complete = complete
	task.downloaded = done
	task.mu.Unlock()

	st := task.Status()
	if st.Files[0].Complete {
		t.Fatal("incomplete file reported complete")
	}
	if st.Downloaded >= st.Total {
		t.Fatalf("downloaded %d >= total %d while incomplete", st.Downloaded, st.Total)
	}
	percent := st.Downloaded * 100 / st.Total
	if percent >= 100 {
		t.Fatalf("percent = %d, want below 100 while incomplete", percent)
	}
}
