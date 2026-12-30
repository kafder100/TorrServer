package torr

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

// testDownloadInfo builds a two-file torrent with 4-byte pieces: piece 1 spans
// the boundary between Movie/a.bin and Movie/b.bin.
func testDownloadInfo() *metainfo.Info {
	return &metainfo.Info{
		Name:        "Movie",
		PieceLength: 4,
		Files: []metainfo.FileInfo{
			{Length: 6, Path: []string{"a.bin"}},
			{Length: 6, Path: []string{"b.bin"}},
		},
		Pieces: make([]byte, 3*20),
	}
}

func TestDownloadStorageWriteReadAcrossFiles(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("ab", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	// Piece 1 covers a.bin[4:6] and b.bin[0:2].
	piece := impl.Piece(info.Piece(1)).(*downloadPiece)
	data := []byte("WXYZ")
	if n, err := piece.WriteAt(data, 0); err != nil || n != len(data) {
		t.Fatalf("WriteAt = %d, %v", n, err)
	}
	// Completion must not trust file size alone: the piece is not marked complete.
	if c := piece.Completion(); c.Complete || !c.Ok {
		t.Fatalf("Completion before MarkComplete = %+v, want incomplete/ok", c)
	}
	if err := piece.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if c := piece.Completion(); !c.Complete || !c.Ok {
		t.Fatalf("Completion after MarkComplete = %+v, want complete/ok", c)
	}

	got := make([]byte, len(data))
	if n, err := piece.ReadAt(got, 0); err != nil || n != len(data) {
		t.Fatalf("ReadAt = %d, %v", n, err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("ReadAt = %q, want %q", got, data)
	}

	aFull, err := downloadFilePath(hash.HexString(), "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	bFull, err := downloadFilePath(hash.HexString(), "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	aData, err := os.ReadFile(aFull)
	if err != nil {
		t.Fatal(err)
	}
	if len(aData) != 6 || !bytes.Equal(aData[4:], []byte("WX")) {
		t.Fatalf("a.bin = %q, want 6 bytes ending in WX", aData)
	}
	bData, err := os.ReadFile(bFull)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bData, []byte("YZ")) {
		t.Fatalf("b.bin = %q, want YZ", bData)
	}
}

func TestDownloadStorageCompletionPersists(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("cd", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	if c := impl.Piece(info.Piece(0)).Completion(); c.Complete {
		t.Fatal("fresh storage reported a complete piece")
	}
	if err := impl.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := impl.Close(); err != nil {
		t.Fatal(err)
	}

	impl2, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	if c := impl2.Piece(info.Piece(0)).Completion(); !c.Complete {
		t.Fatal("marked piece was not restored from pieces.bin")
	}
	if c := impl2.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("unmarked piece was reported complete after reopen")
	}
	if err := impl2.Piece(info.Piece(0)).MarkNotComplete(); err != nil {
		t.Fatal(err)
	}
	if err := impl2.Close(); err != nil {
		t.Fatal(err)
	}

	impl3, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl3.Close()
	if c := impl3.Piece(info.Piece(0)).Completion(); c.Complete {
		t.Fatal("MarkNotComplete was not persisted")
	}
}

func TestDownloadStorageReadMissing(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("ef", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	buf := make([]byte, 4)
	if n, err := impl.Piece(info.Piece(0)).ReadAt(buf, 0); err != io.EOF || n != 0 {
		t.Fatalf("ReadAt missing file = %d, %v, want 0, EOF", n, err)
	}
}
