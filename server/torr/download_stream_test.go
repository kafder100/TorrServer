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
