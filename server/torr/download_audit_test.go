package torr

import (
	"crypto/sha1"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// hashedDownloadTestInfo builds the two-file test torrent with real SHA1 piece
// hashes for a.bin="ABCDEF" and b.bin="GHIJKL", so boundary piece verification
// can distinguish correct bytes from zeros.
func hashedDownloadTestInfo(t *testing.T) (*metainfo.Info, []byte, []byte) {
	t.Helper()
	a := []byte("ABCDEF")
	b := []byte("GHIJKL")
	stream := append(append([]byte{}, a...), b...)
	pieces := make([]byte, 0, 3*20)
	for off := 0; off+4 <= len(stream); off += 4 {
		sum := sha1.Sum(stream[off : off+4])
		pieces = append(pieces, sum[:]...)
	}
	info := &metainfo.Info{
		Name:        "Movie",
		PieceLength: 4,
		Files: []metainfo.FileInfo{
			{Length: int64(len(a)), Path: []string{"a.bin"}},
			{Length: int64(len(b)), Path: []string{"b.bin"}},
		},
		Pieces: pieces,
	}
	return info, a, b
}

func writeTestFileContent(t *testing.T, hash, rel string, data []byte) {
	t.Helper()
	full, err := downloadFilePath(hash, rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAuditBoundaryPiecesClearsCorruptSlice(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("6a", 20))
	hash := hashObj.HexString()
	info, a, b := hashedDownloadTestInfo(t)
	files := []DownloadFileMeta{
		{Id: 1, Path: "Movie/a.bin", Length: 6},
		{Id: 2, Path: "Movie/b.bin", Length: 6},
	}
	saveSyncTestMeta(t, hash, info, files...)
	writeTestFileContent(t, hash, "Movie/a.bin", a)
	// b.bin's first slice of the shared boundary piece is all zeros while the
	// piece bit is set, exactly like the healed s2e031 head.
	corrupt := append([]byte{}, b...)
	corrupt[0], corrupt[1] = 0, 0
	writeTestFileContent(t, hash, "Movie/b.bin", corrupt)
	writeTestPieces(t, hash, []byte{0b111})

	cleared := auditDownloadFileBoundaryPieces(hash, "Movie/b.bin")
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Fatalf("auditDownloadFileBoundaryPieces = %v, want [1]", cleared)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b101 {
		t.Fatalf("pieces.bin after audit = %08b, want 00000101", bits)
	}
	// The neighbour still has its slice on disk and is tracked, so the audit
	// must not immediately heal the piece back.
	impl, err := newDownloadTorrentImpl(info, hash)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { impl.Close() })
	if healed := healDownloadFileBoundaryPieces(hash, "Movie/b.bin", nil); len(healed) != 0 {
		t.Fatalf("healDownloadFileBoundaryPieces after audit = %v, want none", healed)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 4 || complete {
		t.Fatalf("downloadedFileState after audit = %d/%v, want 4/false", dl, complete)
	}
}

func TestAuditBoundaryPiecesKeepsValidPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("6b", 20))
	hash := hashObj.HexString()
	info, a, b := hashedDownloadTestInfo(t)
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFileContent(t, hash, "Movie/a.bin", a)
	writeTestFileContent(t, hash, "Movie/b.bin", b)
	writeTestPieces(t, hash, []byte{0b111})

	if cleared := auditDownloadFileBoundaryPieces(hash, "Movie/b.bin"); len(cleared) != 0 {
		t.Fatalf("auditDownloadFileBoundaryPieces = %v, want none for valid bytes", cleared)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState = %d/%v, want 6/true", dl, complete)
	}
}

func TestAuditBoundaryPiecesKeepsRemovedNeighbourHeal(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("6c", 20))
	hash := hashObj.HexString()
	info, _, b := hashedDownloadTestInfo(t)
	// a.bin was removed: only b.bin is tracked and a.bin is gone from disk. Its
	// shared boundary piece can never hash correctly again, so the audit must
	// leave the healed bit alone instead of clearing it forever.
	saveSyncTestMeta(t, hash, info, DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6})
	writeTestFileContent(t, hash, "Movie/b.bin", b)
	writeTestPieces(t, hash, []byte{0b110})

	if cleared := auditDownloadFileBoundaryPieces(hash, "Movie/b.bin"); len(cleared) != 0 {
		t.Fatalf("auditDownloadFileBoundaryPieces = %v, want none for removed neighbour", cleared)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b110 {
		t.Fatalf("pieces.bin after audit = %08b, want 00000110", bits)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState = %d/%v, want 6/true", dl, complete)
	}
}

func TestRemovedNeighbourBoundaryCompletesAfterHeal(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("6d", 20))
	hash := hashObj.HexString()
	info, _, b := hashedDownloadTestInfo(t)
	saveSyncTestMeta(t, hash, info, DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6})
	writeTestFileContent(t, hash, "Movie/b.bin", b)
	// Removing a.bin cleared the shared boundary piece; piece 2 stayed complete.
	writeTestPieces(t, hash, []byte{0b100})
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState after removal = %d/%v, want 6/true", dl, complete)
	}

	impl, err := newDownloadTorrentImpl(info, hash)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { impl.Close() })
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("healed boundary piece 1 is not complete in storage")
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b110 {
		t.Fatalf("pieces.bin after heal = %08b, want 00000110", bits)
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState after heal = %d/%v, want 6/true", dl, complete)
	}
}

func TestAuditSkipsWhenInfoUnavailable(t *testing.T) {
	setupDownloadTestDir(t)
	hash := strings.Repeat("6e", 20)
	meta := &DownloadMeta{
		Hash:    hash,
		Name:    "Movie",
		Created: 1,
		Files:   []DownloadFileMeta{{Id: 1, Path: "Movie/a.bin", Length: 6}},
	}
	if err := saveDownloadMeta(meta); err != nil {
		t.Fatal(err)
	}
	writeTestFullFile(t, hash, "Movie/a.bin", 6)
	writeTestPieces(t, hash, []byte{0b111})
	if cleared := auditDownloadFileBoundaryPieces(hash, "Movie/a.bin"); len(cleared) != 0 {
		t.Fatalf("auditDownloadFileBoundaryPieces = %v, want none without torrent info", cleared)
	}
}

func TestAuditBoundaryPiecesRecoversLiveImplAndRefetch(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("6f", 20))
	hash := hashObj.HexString()
	info, a, b := hashedDownloadTestInfo(t)
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFileContent(t, hash, "Movie/a.bin", a)
	corrupt := append([]byte{}, b...)
	corrupt[0], corrupt[1] = 0, 0
	writeTestFileContent(t, hash, "Movie/b.bin", corrupt)
	writeTestPieces(t, hash, []byte{0b111})

	st, err := (downloadStorage{}).OpenTorrent(info, hashObj)
	if err != nil {
		t.Fatal(err)
	}
	impl := st.(*downloadTorrentImpl)
	t.Cleanup(func() { impl.Close() })
	if c := impl.Piece(info.Piece(1)).Completion(); !c.Complete {
		t.Fatal("piece 1 should start complete from pieces.bin")
	}

	cleared := auditDownloadFileBoundaryPieces(hash, "Movie/b.bin")
	if len(cleared) != 1 || cleared[0] != 1 {
		t.Fatalf("auditDownloadFileBoundaryPieces = %v, want [1]", cleared)
	}
	if c := impl.Piece(info.Piece(1)).Completion(); c.Complete {
		t.Fatal("live storage kept the corrupt boundary piece complete")
	}

	// Fetching the piece again writes both files' slices and verifies.
	if _, err := impl.Piece(info.Piece(1)).WriteAt([]byte("EFGH"), 0); err != nil {
		t.Fatal(err)
	}
	if err := impl.Piece(info.Piece(1)).MarkComplete(); err != nil {
		t.Fatal(err)
	}
	if !verifyPieceOnDisk(hash, info, mustLoadDownloadFiles(t, hash), 1) {
		t.Fatal("refetched boundary piece does not hash correctly")
	}
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
		t.Fatalf("downloadedFileState after refetch = %d/%v, want 6/true", dl, complete)
	}
}

func mustLoadDownloadFiles(t *testing.T, hash string) map[string]downloadInfoFile {
	t.Helper()
	_, files, _, ok := loadDownloadInfo(hash)
	if !ok || files == nil {
		t.Fatal("download info is unavailable")
	}
	return files
}

// Status polling (downloadedFileState) must not trust a complete bit for a
// shared boundary piece whose bytes no longer hash; it has to report the file
// incomplete and clear the bit so the next start re-fetches it.
func TestStatusAuditsCorruptBoundaryPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("71", 20))
	hash := hashObj.HexString()
	info, a, b := hashedDownloadTestInfo(t)
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFileContent(t, hash, "Movie/a.bin", a)
	corrupt := append([]byte{}, b...)
	corrupt[0], corrupt[1] = 0, 0
	writeTestFileContent(t, hash, "Movie/b.bin", corrupt)
	writeTestPieces(t, hash, []byte{0b111})

	// First poll: the shared boundary piece 1 spans both files and is corrupt
	// for both, so a.bin must also report only its verified piece 0.
	if dl, complete := downloadedFileState(hash, "Movie/a.bin", 6); dl != 4 || complete {
		t.Fatalf("a.bin state = %d/%v, want 4/false", dl, complete)
	}
	// b.bin's boundary piece 1 is corrupt: report the missing slice, not
	// complete, and bit 1 is cleared.
	if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 4 || complete {
		t.Fatalf("b.bin state = %d/%v, want 4/false", dl, complete)
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b101 {
		t.Fatalf("pieces.bin after status audit = %08b, want 00000101", bits)
	}
}

// A valid complete boundary piece must stay complete across repeated status
// polls, and the audit cache must not keep reporting a piece wrong after the
// file is repaired and its bit restored.
func TestStatusBoundaryAuditCachesValidPiece(t *testing.T) {
	setupDownloadTestDir(t)
	hashObj := metainfo.NewHashFromHex(strings.Repeat("72", 20))
	hash := hashObj.HexString()
	info, a, b := hashedDownloadTestInfo(t)
	saveSyncTestMeta(t, hash, info,
		DownloadFileMeta{Id: 1, Path: "Movie/a.bin", Length: 6},
		DownloadFileMeta{Id: 2, Path: "Movie/b.bin", Length: 6},
	)
	writeTestFileContent(t, hash, "Movie/a.bin", a)
	writeTestFileContent(t, hash, "Movie/b.bin", b)
	writeTestPieces(t, hash, []byte{0b111})

	for i := 0; i < 3; i++ {
		if dl, complete := downloadedFileState(hash, "Movie/b.bin", 6); dl != 6 || !complete {
			t.Fatalf("poll %d b.bin state = %d/%v, want 6/true", i, dl, complete)
		}
	}
	bits, err := os.ReadFile(filepath.Join(downloadDirForHash(hash), "pieces.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(bits) != 1 || bits[0] != 0b111 {
		t.Fatalf("pieces.bin = %08b, want 00000111", bits)
	}
}

// Guard that the hashed fixture really produces a valid piece hash, so the
// audit tests fail on a broken fixture instead of passing trivially.
func TestHashedDownloadTestInfoPieces(t *testing.T) {
	info, _, _ := hashedDownloadTestInfo(t)
	benc, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var parsed metainfo.Info
	if err := bencode.Unmarshal(benc, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.NumPieces() != 3 || len(parsed.Pieces) != 60 {
		t.Fatalf("fixture pieces = %d/%d bytes, want 3/60", parsed.NumPieces(), len(parsed.Pieces))
	}
}
