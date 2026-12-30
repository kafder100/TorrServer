package torr

import (
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func resetDLStreams() {
	dlStreams.mu.Lock()
	pending := dlStreams.pending
	dlStreams.counts = make(map[string]int)
	dlStreams.pending = make(map[string]*torrent.Torrent)
	dlStreams.owned = make(map[string]*torrent.Torrent)
	dlStreams.mu.Unlock()
	for _, tor := range pending {
		if tor != nil {
			tor.Drop()
		}
	}
}

func newTestTorrent(t *testing.T) (*torrent.Torrent, string) {
	t.Helper()
	setupDownloadTestDir(t)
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

	info := metainfo.Info{
		Name:        "stream-probe",
		PieceLength: 1 << 10,
		Length:      1 << 10,
		Pieces:      make([]byte, 20),
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	tor, err := cl.AddTorrent(&metainfo.MetaInfo{InfoBytes: infoBytes})
	if err != nil {
		t.Fatal(err)
	}
	return tor, tor.InfoHash().HexString()
}

func torrentClosed(tor *torrent.Torrent) bool {
	select {
	case <-tor.Closed():
		return true
	default:
		return false
	}
}

func TestDownloadStreamStateMachineNilTorrent(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)

	hash := "aa"
	retainDownloadStream(hash)
	retainDownloadStream(hash)
	dropDownloadTorrent(hash, nil)
	if len(dlStreams.pending) != 0 {
		t.Fatalf("nil torrent must not be stored as pending: %v", dlStreams.pending)
	}
	releaseDownloadStream(hash)
	if dlStreams.counts[hash] != 1 {
		t.Fatalf("counts[%s] = %d, want 1", hash, dlStreams.counts[hash])
	}
	releaseDownloadStream(hash)
	if _, ok := dlStreams.counts[hash]; ok {
		t.Fatalf("counts[%s] should be removed after last release", hash)
	}
}

func TestDownloadStreamDefersDropUntilRelease(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)

	tor, hash := newTestTorrent(t)
	retainDownloadStream(hash)
	retainDownloadStream(hash)

	dropDownloadTorrent(hash, tor)
	if dlStreams.pending[hash] != tor {
		t.Fatal("dropDownloadTorrent should store the torrent as pending while streams are active")
	}
	if torrentClosed(tor) {
		t.Fatal("torrent must not be dropped while a stream is active")
	}

	releaseDownloadStream(hash)
	if dlStreams.pending[hash] != tor {
		t.Fatal("pending torrent must survive while another stream is still active")
	}
	if torrentClosed(tor) {
		t.Fatal("torrent must not be dropped while another stream is active")
	}

	releaseDownloadStream(hash)
	if _, ok := dlStreams.pending[hash]; ok {
		t.Fatal("pending torrent should be removed after the last release")
	}
	select {
	case <-tor.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("torrent should be dropped after the last stream released")
	}
}

func TestCancelPendingDrop(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)

	tor, hash := newTestTorrent(t)
	retainDownloadStream(hash)
	dropDownloadTorrent(hash, tor)
	if dlStreams.pending[hash] != tor {
		t.Fatal("expected pending torrent")
	}

	cancelPendingDrop(hash, tor)
	if _, ok := dlStreams.pending[hash]; ok {
		t.Fatal("cancelPendingDrop should clear the pending torrent")
	}
	releaseDownloadStream(hash)
	if torrentClosed(tor) {
		t.Fatal("torrent adopted by a new task must not be dropped on release")
	}
}

func TestForceDropDownloadTorrent(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)

	tor, hash := newTestTorrent(t)
	retainDownloadStream(hash)
	dropDownloadTorrent(hash, tor)
	if dlStreams.pending[hash] != tor {
		t.Fatal("expected pending torrent")
	}

	forceDropDownloadTorrent(hash)
	if _, ok := dlStreams.pending[hash]; ok {
		t.Fatal("forceDropDownloadTorrent should clear the pending torrent")
	}
	select {
	case <-tor.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("forceDropDownloadTorrent should drop the torrent immediately")
	}
	releaseDownloadStream(hash)
}

func TestDownloadStreamOwnedTorrentNotDropped(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)

	tor, hash := newTestTorrent(t)
	dlStreams.mu.Lock()
	dlStreams.owned[hash] = tor
	dlStreams.mu.Unlock()

	got, release, err := acquireDownloadTorrentForFile(hash, 1, "stream-probe")
	if err != nil || got != tor || release == nil {
		t.Fatalf("acquireDownloadTorrentForFile = %v, release=%v, %v, want owned torrent", got, release != nil, err)
	}
	dropDownloadTorrent(hash, tor)
	if dlStreams.pending[hash] != tor {
		t.Fatal("dropDownloadTorrent should defer the drop while a stream is active")
	}
	release()
	if torrentClosed(tor) {
		t.Fatal("an owned torrent must not be dropped on release")
	}
	if _, ok := dlStreams.pending[hash]; ok {
		t.Fatal("pending entry should be cleared on release")
	}

	unmarkDownloadTorrentOwned(hash, tor)
	dropDownloadTorrent(hash, tor)
	select {
	case <-tor.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("torrent should be dropped after ownership is removed")
	}
}

func TestAcquireDownloadTorrentForFile(t *testing.T) {
	resetDLStreams()
	t.Cleanup(resetDLStreams)
	setupDownloadTestDir(t)
	initTestGlobals(t)

	bt := NewBTS()
	cfg := torrent.NewDefaultClientConfig()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.DisableUTP = true
	cfg.DisableIPv6 = true
	cfg.NoDefaultPortForwarding = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bt.config = cfg
	bt.client = cl
	oldBts := bts
	InitApiHelper(bt)
	t.Cleanup(func() {
		closeDownloadClient()
		cl.Close()
		bts = oldBts
	})

	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	hashHex := metainfo.MetaInfo{InfoBytes: infoBytes}.HashInfoBytes().HexString()
	meta := &DownloadMeta{
		Hash:      hashHex,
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

	// A file that is not in the download metadata is not managed by the
	// download system.
	if tor, release, err := acquireDownloadTorrentForFile(hashHex, 99, "Movie/other.bin"); err != nil || tor != nil || release != nil {
		t.Fatalf("unmanaged file: tor=%v release=%v err=%v, want nil/nil/nil", tor, release != nil, err)
	}

	tor, release, err := acquireDownloadTorrentForFile(hashHex, 1, "Movie/a.bin")
	if err != nil {
		t.Fatalf("acquireDownloadTorrentForFile: %v", err)
	}
	if tor == nil || release == nil {
		t.Fatal("acquireDownloadTorrentForFile returned no torrent for a managed file")
	}
	found := false
	for _, f := range tor.Files() {
		if f.Path() == "Movie/a.bin" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("acquired torrent does not contain Movie/a.bin")
	}
	dlStreams.mu.Lock()
	pending := dlStreams.pending[hashHex]
	dlStreams.mu.Unlock()
	if pending != tor {
		t.Fatal("acquired torrent should be pending until released")
	}
	release()
	select {
	case <-tor.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("released torrent should be dropped")
	}
}
