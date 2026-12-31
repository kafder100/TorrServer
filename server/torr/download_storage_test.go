package torr

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/bencode"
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
	// Write the piece data so the file on disk covers it; the bitmap is
	// validated against file sizes on reopen.
	piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece0.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece0.MarkComplete(); err != nil {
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

func TestDownloadStorageClearsMissingFilePieces(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("12", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	for p := 0; p < info.NumPieces(); p++ {
		piece := impl.Piece(info.Piece(p)).(*downloadPiece)
		if _, err := piece.WriteAt(make([]byte, piece.length), 0); err != nil {
			t.Fatal(err)
		}
		if err := piece.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	if err := impl.Close(); err != nil {
		t.Fatal(err)
	}

	bFull, err := downloadFilePath(hash.HexString(), "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bFull); err != nil {
		t.Fatal(err)
	}

	impl2, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl2.Close()
	if c := impl2.Piece(info.Piece(0)).Completion(); !c.Complete {
		t.Fatal("piece 0 (a.bin only) should stay complete")
	}
	// Piece 1 was complete before b.bin was removed and is shared with a.bin,
	// which is still complete on disk, so it is healed back to complete.
	if c := impl2.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("piece 1 shared with surviving a.bin should be repaired to complete")
	}
	if c := impl2.Piece(info.Piece(2)).Completion(); c.Complete {
		t.Fatal("piece 2 belongs to the missing b.bin and must be cleared")
	}
}

func TestDownloadStorageReadMissingClearsCompletion(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("34", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()
	piece := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	// Close releases the cached file handle so the file can be removed on
	// Windows; the storage stays usable and reopens files on demand.
	if err := impl.Close(); err != nil {
		t.Fatal(err)
	}
	aFull, err := downloadFilePath(hash.HexString(), "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(aFull); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if n, err := piece.ReadAt(buf, 0); err != io.EOF || n != 0 {
		t.Fatalf("ReadAt after file removal = %d, %v, want 0, EOF", n, err)
	}
	if c := piece.Completion(); c.Complete {
		t.Fatal("ReadAt on a missing file must clear the piece completion bit")
	}
}

func TestDownloadStorageWrittenProgress(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("78", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece0.WriteAt([]byte("AB"), 0); err != nil {
		t.Fatal(err)
	}
	if got := impl.fileWritten("Movie/a.bin"); got != 2 {
		t.Fatalf("fileWritten = %d, want 2", got)
	}
	if _, err := piece0.WriteAt([]byte("CD"), 2); err != nil {
		t.Fatal(err)
	}
	if err := piece0.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if got := impl.fileWritten("Movie/a.bin"); got != 0 {
		t.Fatalf("fileWritten after MarkComplete = %d, want 0", got)
	}
	if c := piece0.Completion(); !c.Complete {
		t.Fatal("piece 0 should be complete")
	}
}

func TestDownloadStorageCloseFileForPathReleasesHandle(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("8a", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece0.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if !impl.closeFileForPath("Movie/a.bin") {
		t.Fatal("closeFileForPath did not close the cached handle")
	}
	aFull, err := downloadFilePath(hash.HexString(), "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(aFull); err != nil {
		t.Fatalf("remove a.bin after closeFileForPath: %v", err)
	}
	if n, err := piece0.ReadAt(make([]byte, 4), 0); err != io.EOF || n != 0 {
		t.Fatalf("ReadAt after closeFileForPath = %d, %v, want 0, EOF", n, err)
	}
	if _, err := os.Stat(aFull); !os.IsNotExist(err) {
		t.Fatalf("ReadAt recreated the removed file: %v", err)
	}
}

func TestClearDownloadFilePiecesClosesAllImpls(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("8b", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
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
	// The hash map only keeps the second impl; the first still holds a handle.
	for _, impl := range impls {
		piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
		if _, err := piece0.WriteAt([]byte("ABCD"), 0); err != nil {
			t.Fatal(err)
		}
	}
	clearDownloadFilePieces(hash, "Movie/a.bin")
	aFull, err := downloadFilePath(hash, "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(aFull); err != nil {
		t.Fatalf("remove a.bin after clearDownloadFilePieces: %v", err)
	}
	for i, impl := range impls {
		impl.mu.Lock()
		_, open := impl.open[aFull]
		impl.mu.Unlock()
		if open {
			t.Fatalf("impl %d still has a handle for a.bin", i)
		}
	}
}

func TestDownloadStorageRemoveFile(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("56", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	// Piece 0 belongs to a.bin; piece 2 belongs to b.bin.
	piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece0.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece0.MarkComplete(); err != nil {
		t.Fatal(err)
	}
	piece2 := impl.Piece(info.Piece(2)).(*downloadPiece)
	if _, err := piece2.WriteAt([]byte("IJKL"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece2.MarkComplete(); err != nil {
		t.Fatal(err)
	}

	cleared := impl.removeFile("Movie/b.bin")
	if len(cleared) != 1 || cleared[0] != 2 {
		t.Fatalf("removeFile cleared %v, want [2]", cleared)
	}
	if c := impl.Piece(info.Piece(2)).Completion(); c.Complete {
		t.Fatal("piece 2 should be cleared after removing b.bin")
	}
	if c := impl.Piece(info.Piece(0)).Completion(); !c.Complete {
		t.Fatal("piece 0 (a.bin) should stay complete")
	}

	// The handle must be released so the file can be removed on Windows.
	bFull, err := downloadFilePath(hash.HexString(), "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bFull); err != nil {
		t.Fatalf("remove b.bin after removeFile: %v", err)
	}
	// Writing to the removed file must be ignored and must not recreate it.
	piece2b := impl.Piece(info.Piece(2)).(*downloadPiece)
	if n, err := piece2b.WriteAt([]byte("IJKL"), 0); err != nil || n != 0 {
		t.Fatalf("WriteAt to removed file = %d, %v, want 0, nil", n, err)
	}
	if _, err := os.Stat(bFull); !os.IsNotExist(err) {
		t.Fatalf("WriteAt recreated the removed file: %v", err)
	}
}

func TestDownloadStorageRemoveFileKeepsSharedBoundaryPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("9a", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	for p := 0; p < info.NumPieces(); p++ {
		piece := impl.Piece(info.Piece(p)).(*downloadPiece)
		if _, err := piece.WriteAt(make([]byte, piece.length), 0); err != nil {
			t.Fatal(err)
		}
		if err := piece.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}

	// Piece 0 belongs to a.bin only; piece 1 is shared with b.bin, which is
	// still on disk. Removing a.bin must keep piece 1 and piece 2 complete.
	cleared := impl.removeFile("Movie/a.bin")
	if len(cleared) != 1 || cleared[0] != 0 {
		t.Fatalf("removeFile(a.bin) cleared %v, want [0]", cleared)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("shared boundary piece 1 must stay complete while b.bin exists")
	}
	if c := impl.Piece(info.Piece(2)).Completion(); !c.Complete {
		t.Fatal("piece 2 belonging to b.bin must stay complete")
	}

	// Once b.bin is removed too no surviving file overlaps pieces 1 and 2.
	cleared = impl.removeFile("Movie/b.bin")
	if len(cleared) != 2 || cleared[0] != 1 || cleared[1] != 2 {
		t.Fatalf("removeFile(b.bin) cleared %v, want [1 2]", cleared)
	}
}

func TestDownloadStorageRepairsBoundaryPieceOnOpen(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("9b", 20))
	info := testDownloadInfo()
	// b.bin is complete on disk while a.bin was removed. pieces.bin lost the
	// shared boundary piece 1 but kept piece 2 (b.bin only).
	writeTestFullFile(t, hash.HexString(), "Movie/b.bin", 6)
	writeTestPieces(t, hash.HexString(), []byte{0b100})

	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	if c := impl.Piece(info.Piece(0)).Completion(); c.Complete {
		t.Fatal("piece 0 (missing a.bin) must stay incomplete")
	}
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("shared boundary piece 1 was not repaired for b.bin")
	}
	if c := impl.Piece(info.Piece(2)).Completion(); !c.Complete {
		t.Fatal("piece 2 should stay complete")
	}
	if err := impl.Close(); err != nil {
		t.Fatal(err)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash.HexString()), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b110 {
		t.Fatalf("pieces.bin after repair = %08b, want 110", bits)
	}
}

func TestDownloadStorageMarkNotCompleteResetsWritten(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("7a", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()

	piece0 := impl.Piece(info.Piece(0)).(*downloadPiece)
	if _, err := piece0.WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if got := impl.fileWritten("Movie/a.bin"); got != 4 {
		t.Fatalf("fileWritten = %d, want 4", got)
	}
	if err := piece0.MarkNotComplete(); err != nil {
		t.Fatal(err)
	}
	if got := impl.fileWritten("Movie/a.bin"); got != 0 {
		t.Fatalf("fileWritten after MarkNotComplete = %d, want 0", got)
	}
}

func TestDownloadStorageClearPiecesBeyondTruncatedFile(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("7d", 20))
	info := testDownloadInfo()
	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()
	if _, err := impl.Piece(info.Piece(0)).WriteAt([]byte("ABCD"), 0); err != nil {
		t.Fatal(err)
	}
	if err := impl.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	aFull, err := downloadFilePath(hash.HexString(), "Movie/a.bin")
	if err != nil {
		t.Fatal(err)
	}
	// Truncate the file so piece 0 no longer has its bytes on disk.
	if err := os.Truncate(aFull, 2); err != nil {
		t.Fatal(err)
	}
	cleared := impl.clearPiecesBeyondFileSize("Movie/a.bin")
	if len(cleared) != 1 || cleared[0] != 0 {
		t.Fatalf("clearPiecesBeyondFileSize = %v, want [0]", cleared)
	}
	if c := impl.Piece(info.Piece(0)).Completion(); c.Complete {
		t.Fatal("piece 0 must be cleared for a truncated file")
	}
}

func TestDownloadStorageHealsUntrackedBoundaryPieceLive(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("7b", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	// Only a.bin is tracked; b.bin's bytes are never written, so piece 1
	// (a.bin[4:6] + b.bin[0:2]) can never pass hash verification.
	meta := &DownloadMeta{
		Hash:      hash,
		Name:      "Movie",
		Created:   1,
		InfoBytes: infoBytes,
		Files:     []DownloadFileMeta{{Id: 1, Path: "Movie/a.bin", Length: 6}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)

	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })

	// Complete piece 0 after the torrent opened, as a live download does. Healing
	// at open cannot fire yet because piece 0 was still missing.
	if err := impl.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("piece 1 must not be complete before healing")
	}
	healed := healDownloadFileBoundaryPieces(hash, "Movie/a.bin", nil)
	if len(healed) != 1 || healed[0] != 1 {
		t.Fatalf("healDownloadFileBoundaryPieces = %v, want [1]", healed)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("piece 1 was not healed to complete")
	}
	if c := impl.Piece(info.Piece(2)).Completion(); c.Complete {
		t.Fatal("piece 2 belongs to untracked b.bin and must stay incomplete")
	}
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState after heal = %d/%v, want 6/true", dl, complete)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b011 {
		t.Fatalf("pieces.bin after heal = %08b, want 00000011", bits)
	}
}

func TestDownloadStorageKeepsBoundaryForTrackedNeighbourLive(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("7c", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	// b.bin is tracked but has no bytes on disk yet. While b.bin is not being
	// fetched it can never supply its slice, so the boundary is healed; while
	// the task is fetching it (active) the boundary must stay unhealed.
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

	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })
	if err := impl.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if healed := healDownloadFileBoundaryPieces(hash, "Movie/a.bin", map[string]bool{"Movie/b.bin": true}); len(healed) != 0 {
		t.Fatalf("healDownloadFileBoundaryPieces = %v, want none while neighbour is active", healed)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("piece 1 must stay incomplete while the neighbour is being fetched")
	}

	// A neighbour that is tracked and complete on disk may still be written.
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	if healed := healDownloadFileBoundaryPieces(hash, "Movie/a.bin", nil); len(healed) != 0 {
		t.Fatalf("healDownloadFileBoundaryPieces = %v, want none for neighbour on disk", healed)
	}

	// With the neighbour gone and not active, the unverifiable boundary heals.
	bFull, err := downloadFilePath(hash, "Movie/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bFull); err != nil {
		t.Fatal(err)
	}
	if healed := healDownloadFileBoundaryPieces(hash, "Movie/a.bin", nil); len(healed) != 1 || healed[0] != 1 {
		t.Fatalf("healDownloadFileBoundaryPieces = %v, want [1] for missing tracked neighbour", healed)
	}
}

func TestDownloadStorageRepairSkipsBoundaryWithNeighbourOnDisk(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("9c", 20))
	info := testDownloadInfo()
	// Both files exist; piece 1 is genuinely not downloaded yet, so it must
	// not be repaired just because b.bin has all its other pieces.
	writeTestFullFile(t, hash.HexString(), "Movie/a.bin", 6)
	writeTestFullFile(t, hash.HexString(), "Movie/b.bin", 6)
	writeTestPieces(t, hash.HexString(), []byte{0b100})

	impl, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	defer impl.Close()
	if c := impl.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("piece 1 must stay incomplete while a.bin exists on disk")
	}
}

func TestDownloadStorageSharedBitmapAcrossImpls(t *testing.T) {
	setupDownloadTestDir(t)
	hash := metainfo.NewHashFromHex(strings.Repeat("5a", 20))
	info := testDownloadInfo()
	implA, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}
	implB, err := newDownloadTorrentImpl(info, hash.HexString())
	if err != nil {
		t.Fatal(err)
	}

	// A completes piece 0 while B is still open. B must see the bit and its
	// close must not flush an older bitmap that loses it.
	if err := implA.Piece(info.Piece(0)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if c := implB.Piece(info.Piece(0)).Completion(); !c.Complete {
		t.Fatal("second impl did not see a piece completed by the first impl")
	}
	if err := implB.Piece(info.Piece(2)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if err := implB.Close(); err != nil {
		t.Fatal(err)
	}
	if c := implA.Piece(info.Piece(0)).Completion(); !c.Complete {
		t.Fatal("closing the second impl lost piece 0 from the shared bitmap")
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash.HexString()), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b101 {
		t.Fatalf("pieces.bin after closing second impl = %08b, want 00000101", bits)
	}
	if err := implA.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadStorageNeverHealsInternalMissingPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("5b", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestFullFile(t, hash, "Movie/b.bin", 6)
	// Piece 0 (a.bin interior) is missing; piece 1 (shared boundary) and
	// piece 2 (b.bin interior) are complete.
	writeTestPieces(t, hash, []byte{0b110})
	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })
	if healed := healDownloadFileBoundaryPieces(hash, "Movie/a.bin", nil); len(healed) != 0 {
		t.Fatalf("healDownloadFileBoundaryPieces = %v, want none for an internal missing piece", healed)
	}
	if c := impl.Piece(info.Piece(0)).Completion(); c.Complete {
		t.Fatal("internal piece 0 must stay incomplete")
	}
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 2 || complete {
		t.Fatalf("downloadedFileState = %d/%v, want 2/false", dl, complete)
	}
}

func TestFlushDownloadStorageNowPersistsLiveBitmap(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("5c", 20))
	hash := hashObj.HexString()
	info := testDownloadInfo()
	saveSyncTestMeta(t, hash, info, DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6})
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })
	for p := 0; p <= 1; p++ {
		if err := impl.Piece(info.Piece(p)).MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	piecesPath := filepath.Join(downloadDirForHash(hash), "pieces.bin")
	if _, err := os.Stat(piecesPath); !os.IsNotExist(err) {
		t.Fatalf("pieces.bin was written before the flush interval elapsed: %v", err)
	}
	if err := flushDownloadStorageNow(hash); err != nil {
		t.Fatal(err)
	}
	bits, err := os.ReadFile(piecesPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b011 {
		t.Fatalf("pieces.bin = %08b, want 00000011", bits)
	}
	if dl, complete, ok := downloadedFileStateFromBitmap(hash, "Movie/a.bin", 6); !ok || dl != 6 || !complete {
		t.Fatalf("downloadedFileStateFromBitmap = %d/%v/%v, want 6/true/true", dl, complete, ok)
	}
}
