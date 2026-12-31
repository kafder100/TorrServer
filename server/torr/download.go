package torr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/missinggo/conntrack"
	"github.com/anacrolix/torrent"

	"server/log"
	"server/settings"
	"server/torr/state"
	"server/torr/utils"
	utils2 "server/utils"
)

type DownloadState string

const (
	DownloadQueued      DownloadState = "queued"
	DownloadDownloading DownloadState = "downloading"
	DownloadDone        DownloadState = "done"
	DownloadError       DownloadState = "error"
	DownloadCanceled    DownloadState = "canceled"
	DownloadPartial     DownloadState = "partial"
	DownloadPaused      DownloadState = "paused"
)

type DownloadFileStatus struct {
	Id         int    `json:"id"`
	Path       string `json:"path"`
	Length     int64  `json:"length"`
	Downloaded int64  `json:"downloaded"`
	Complete   bool   `json:"complete"`
	Selected   bool   `json:"selected,omitempty"`
	Paused     bool   `json:"paused,omitempty"`
	InUse      bool   `json:"in_use,omitempty"`
}

type DownloadStatus struct {
	Hash       string               `json:"hash"`
	Name       string               `json:"name,omitempty"`
	Title      string               `json:"title,omitempty"`
	State      DownloadState        `json:"state"`
	Error      string               `json:"error,omitempty"`
	Total      int64                `json:"total"`
	Downloaded int64                `json:"downloaded"`
	Speed      float64              `json:"speed"`
	Peers      int                  `json:"peers,omitempty"`
	TotalPeers int                  `json:"total_peers,omitempty"`
	Seeds      int                  `json:"seeds,omitempty"`
	Files      []DownloadFileStatus `json:"files"`
	Path       string               `json:"path,omitempty"`
	Started    int64                `json:"started,omitempty"`
	Finished   int64                `json:"finished,omitempty"`
}

type downloadTask struct {
	mu         sync.Mutex
	hash       string
	name       string
	title      string
	meta       *DownloadMeta
	dlTorrent  *torrent.Torrent
	allFiles   []DownloadFileMeta // full torrent file list
	fileIDs    map[int]bool       // nil = all files
	state      DownloadState
	errMsg     string
	files      []DownloadFileStatus
	total      int64
	downloaded int64
	speed      float64
	started    int64
	finished   int64
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	// audited records target files whose shared boundary pieces were already
	// hash-checked in this task, so the repair runs once per target instead of
	// re-reading boundary pieces every progress tick.
	audited map[string]bool
}

type downloadManager struct {
	mu    sync.Mutex
	tasks map[string]*downloadTask
}

var downloads = &downloadManager{tasks: make(map[string]*downloadTask)}

var dlClientMu sync.Mutex
var dlClient *torrent.Client

// getDownloadClient returns the dedicated client used for full downloads. It
// uses downloadStorage instead of the torrstor RAM cache, so downloaded data
// goes straight to the final files on disk.
func getDownloadClient() (*torrent.Client, error) {
	dlClientMu.Lock()
	defer dlClientMu.Unlock()
	if dlClient != nil {
		return dlClient, nil
	}
	if bts == nil {
		return nil, errors.New("BT client not connected")
	}
	bts.mu.RLock()
	if bts.client == nil || bts.config == nil {
		bts.mu.RUnlock()
		return nil, errors.New("BT client not connected")
	}
	cfg := *bts.config
	bts.mu.RUnlock()
	cfg.DefaultStorage = &downloadStorage{}
	cfg.ListenPort = 0
	cfg.NoDefaultPortForwarding = true
	cfg.LocalServiceDiscovery = nil
	cfg.Seed = true
	cfg.NoUpload = settings.BTsets.DisableUpload
	cfg.DisableAcceptRateLimiting = true
	// The main client's ConnTracker is shared mutable state; a separate instance
	// keeps the download client's connection accounting independent.
	cfg.ConnTracker = conntrack.NewInstance()
	cfg.ConnTracker.SetNoMaxEntries()
	cfg.ConnTracker.Timeout = func(conntrack.Entry) time.Duration { return 0 }
	cfg.PeerID = utils.PeerIDRandom("-qB4390-")
	client, err := torrent.NewClient(&cfg)
	if err != nil {
		return nil, err
	}
	dlClient = client
	return client, nil
}

func closeDownloadClient() {
	dlClientMu.Lock()
	defer dlClientMu.Unlock()
	if dlClient != nil {
		dlClient.Close()
		dlClient = nil
	}
}

// StartDownload downloads one file (index > 0) or the whole torrent (index <= 0)
// to the download directory. If a download for the same hash is already active,
// the requested file (or all files) is added to that task so several files are
// downloaded in parallel. It returns immediately; progress is reported by
// GetDownloadStatus / ListDownloads.
func StartDownload(hashHex string, index int) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()

	for {
		downloads.mu.Lock()
		task, ok := downloads.tasks[hashHex]
		downloads.mu.Unlock()
		if ok {
			added, err := task.addTarget(index)
			if err != nil {
				return nil, err
			}
			if added {
				return task.Status(), nil
			}
			// The task is finishing or finished: wait for its torrent to be
			// dropped, then start a fresh task.
			select {
			case <-task.done:
			case <-time.After(10 * time.Second):
			}
			downloads.mu.Lock()
			if downloads.tasks[hashHex] == task {
				delete(downloads.tasks, hashHex)
			}
			downloads.mu.Unlock()
			continue
		}

		tor := GetTorrent(hashHex)
		if tor != nil && tor.Stat == state.TorrentInDB && tor.TorrentSpec != nil {
			if t2, err := AddTorrent(tor.TorrentSpec, tor.Title, tor.Poster, tor.Data, tor.Category); err == nil {
				tor = t2
			}
		}
		if tor == nil {
			tor = AddTorrentFromDownloadMeta(hashHex)
		}
		if tor == nil {
			return nil, errors.New("torrent not found")
		}
		if !tor.GotInfo() {
			return nil, errors.New("torrent connection timeout")
		}

		st := tor.Status()
		if len(st.FileStats) == 0 {
			return nil, errors.New("torrent has no files")
		}
		allFiles := make([]DownloadFileMeta, 0, len(st.FileStats))
		for _, f := range st.FileStats {
			allFiles = append(allFiles, DownloadFileMeta{Id: f.Id, Path: f.Path, Length: f.Length})
		}
		var targetIDs map[int]bool
		if index > 0 {
			found := false
			for _, f := range allFiles {
				if f.Id == index {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("file with id %v not found", index)
			}
			targetIDs = map[int]bool{index: true}
		}

		started := time.Now().Unix()
		meta := &DownloadMeta{
			Hash:     hashHex,
			Name:     tor.Name(),
			Title:    tor.Title,
			Poster:   tor.Poster,
			Category: tor.Category,
			Created:  started,
		}
		if tor.TorrentSpec != nil {
			meta.Trackers = tor.TorrentSpec.Trackers
			meta.InfoBytes = tor.TorrentSpec.InfoBytes
		}
		if len(meta.InfoBytes) == 0 && tor.Torrent != nil && tor.Torrent.Info() != nil {
			meta.InfoBytes = tor.Torrent.Metainfo().InfoBytes
		}

		var existingFiles []DownloadFileMeta
		if existing, err := LoadDownloadMeta(hashHex); err == nil && existing != nil {
			existingFiles = existing.Files
			if existing.Created > 0 {
				meta.Created = existing.Created
			}
		}
		var newFiles []DownloadFileMeta
		for _, f := range allFiles {
			if targetIDs != nil && !targetIDs[f.Id] {
				continue
			}
			newFiles = append(newFiles, f)
		}
		meta.Files = mergeDownloadFiles(existingFiles, newFiles)
		applyDownloadSelection(meta.Files, targetIDs)
		// A newly tracked file may share a boundary piece that a neighbour
		// already completed before this file existed, when its bytes were not
		// written. Clear those pieces so they are fetched and verified again.
		if added := addedDownloadPaths(existingFiles, meta.Files); len(added) > 0 {
			clearNewFileBoundaryPieces(hashHex, added, trackedPathsFromFiles(meta.Files))
		}

		ctx, cancel := context.WithCancel(context.Background())
		task = &downloadTask{
			hash:     hashHex,
			name:     meta.Name,
			title:    meta.Title,
			meta:     meta,
			allFiles: allFiles,
			fileIDs:  targetIDs,
			state:    DownloadQueued,
			started:  meta.Created,
			ctx:      ctx,
			cancel:   cancel,
			done:     make(chan struct{}),
			audited:  make(map[string]bool),
		}
		for _, f := range meta.Files {
			dl, complete := downloadedFileState(hashHex, f.Path, f.Length)
			task.files = append(task.files, DownloadFileStatus{
				Id:         f.Id,
				Path:       f.Path,
				Length:     f.Length,
				Downloaded: dl,
				Complete:   complete,
				Selected:   f.Selected,
			})
			if targetIDs == nil || targetIDs[f.Id] {
				task.total += f.Length
				task.downloaded += dl
			}
		}

		downloads.mu.Lock()
		if _, ok := downloads.tasks[hashHex]; ok {
			downloads.mu.Unlock()
			cancel()
			continue
		}
		downloads.tasks[hashHex] = task
		downloads.mu.Unlock()

		go task.run()
		return task.Status(), nil
	}
}

// applyDownloadSelection marks exactly the target files as selected and clears
// the flag on every other merged entry, so a file marked selected by an earlier
// download is not shown as downloading when this task only targets another one.
// Paused is cleared too: a fresh task never starts with paused entries, and a
// resumed target must not keep its stale paused flag. A nil targetIDs selects
// every file.
func applyDownloadSelection(files []DownloadFileMeta, targetIDs map[int]bool) {
	for i := range files {
		files[i].Selected = targetIDs == nil || targetIDs[files[i].Id]
		files[i].Paused = false
	}
}

func (t *downloadTask) run() {
	defer func() {
		downloads.mu.Lock()
		if downloads.tasks[t.hash] == t {
			delete(downloads.tasks, t.hash)
		}
		downloads.mu.Unlock()
		close(t.done)
	}()
	defer t.cancel()

	t.setState(DownloadDownloading)
	log.TLogln("Download start:", t.hash)

	stopSpeed := make(chan struct{})
	defer close(stopSpeed)
	go t.speedLoop(stopSpeed)

	t.mu.Lock()
	metaSnap := t.metaSnapshotLocked()
	t.mu.Unlock()
	if err := saveDownloadMeta(metaSnap); err != nil {
		t.fail(err)
		return
	}

	client, err := getDownloadClient()
	if err != nil {
		t.fail(err)
		return
	}
	hash, ok := hashFromHex(t.hash)
	if !ok {
		t.fail(fmt.Errorf("invalid hash %q", t.hash))
		return
	}
	spec := &torrent.TorrentSpec{
		InfoHash:    hash,
		InfoBytes:   metaSnap.InfoBytes,
		DisplayName: metaSnap.Name,
		Trackers:    metaSnap.Trackers,
	}
	tor, err := addOwnedDownloadTorrent(client, t.hash, spec)
	if err != nil {
		t.fail(err)
		return
	}
	defer func() {
		t.setDLTorrent(nil)
		unmarkDownloadTorrentOwned(t.hash, tor)
		dropDownloadTorrent(t.hash, tor)
	}()

	select {
	case <-tor.GotInfo():
	case <-t.ctx.Done():
		t.canceled()
		return
	case <-tor.Closed():
		t.fail(errors.New("torrent closed"))
		return
	case <-time.After(time.Minute):
		t.fail(errors.New("torrent info timeout"))
		return
	}

	fileByPath := make(map[string]*torrent.File)
	for _, f := range tor.Files() {
		fileByPath[f.Path()] = f
	}

	// Publish dlTorrent and snapshot the current targets under the same lock so
	// addTarget either sees dlTorrent or is included in this snapshot.
	t.mu.Lock()
	t.dlTorrent = tor
	fileIDs := t.fileIDs
	var targets []*torrent.File
	if fileIDs != nil {
		for i := range t.files {
			if !fileIDs[t.files[i].Id] {
				continue
			}
			if f := fileByPath[t.files[i].Path]; f != nil {
				targets = append(targets, f)
			}
		}
	}
	t.mu.Unlock()

	if fileIDs == nil {
		tor.DownloadAll()
	} else {
		for _, f := range targets {
			f.Download()
		}
	}
	reapplyWatchedPriorities(t.hash)

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	lastLog := time.Now()
	for {
		select {
		case <-t.ctx.Done():
			t.canceled()
			return
		case <-tor.Closed():
			t.fail(errors.New("torrent closed"))
			return
		default:
		}

		t.mu.Lock()
		allComplete := true
		hasTarget := false
		for i := range t.files {
			fs := &t.files[i]
			isTarget := t.fileIDs == nil || t.fileIDs[fs.Id]
			var done int64
			var complete bool
			var file *torrent.File
			if isTarget {
				file = fileByPath[fs.Path]
			}
			if file != nil {
				if isTarget {
					if t.audited == nil {
						t.audited = make(map[string]bool)
					}
					if !t.audited[fs.Path] {
						t.audited[fs.Path] = true
						for _, p := range auditDownloadFileBoundaryPieces(t.hash, fs.Path) {
							tor.Piece(p).UpdateCompletion()
						}
					}
					syncTargetFilePieces(tor, t.hash, file, fs.Path)
				}
				// The storage bitmap is authoritative: the torrent's cached
				// piece state does not learn about a piece cleared or healed
				// in storage until it is resynchronised.
				dl, doneComplete, ok := downloadedFileStateLive(t.hash, fs.Path, fs.Length)
				if !ok {
					verified := fileDownloaded(file)
					dl = verified
					doneComplete = verified >= fs.Length
				}
				done = dl
				complete = doneComplete
				if isTarget {
					// Include bytes written for not-yet-verified pieces so the
					// progress moves while a 4 MB piece is still in flight.
					done, complete = downloadTaskFileProgress(fs.Length, done, downloadFileWritten(t.hash, fs.Path), complete, true)
				}
			} else {
				// Not a target of this task (or missing from the torrent):
				// trust the file on disk.
				done, complete = downloadedFileState(t.hash, fs.Path, fs.Length)
			}
			if isTarget {
				hasTarget = true
				if done != fs.Downloaded {
					t.downloaded += done - fs.Downloaded
				}
				if !complete {
					allComplete = false
				}
			}
			fs.Downloaded = done
			fs.Complete = complete
		}
		if !hasTarget {
			allComplete = true
		}
		flushDownloadStorage(t.hash)
		if allComplete {
			// The done state must be backed by the persisted bitmap: flush the
			// live bits and re-check every target against pieces.bin so a file
			// is never reported done while a piece is unverified.
			if err := flushDownloadStorageNow(t.hash); err != nil {
				log.TLogln("Download flush error:", t.hash, err)
			}
			for i := range t.files {
				fs := &t.files[i]
				if t.fileIDs != nil && !t.fileIDs[fs.Id] {
					continue
				}
				dl, complete, ok := downloadedFileStateFromBitmap(t.hash, fs.Path, fs.Length)
				if !ok || complete {
					continue
				}
				allComplete = false
				if dl != fs.Downloaded {
					t.downloaded += dl - fs.Downloaded
					fs.Downloaded = dl
				}
				fs.Complete = false
			}
		}
		if allComplete {
			t.state = DownloadDone
			t.finished = time.Now().Unix()
			t.speed = 0
			t.mu.Unlock()
			log.TLogln("Download done:", t.hash)
			return
		}
		downloaded := t.downloaded
		total := t.total
		speed := t.speed
		t.mu.Unlock()

		if time.Since(lastLog) >= time.Second {
			lastLog = time.Now()
			stats := tor.Stats()
			percent := 0.0
			if total > 0 {
				percent = float64(downloaded) * 100 / float64(total)
			}
			log.TLogln("Download:", t.hash,
				utils2.Format(float64(downloaded)), "/", utils2.Format(float64(total)),
				fmt.Sprintf("(%.1f%%)", percent),
				"Speed:", utils2.Format(speed),
				"Peers:", stats.ActivePeers, "/", stats.TotalPeers,
				"[ Seeds:", stats.ConnectedSeeders, "]")
		}

		select {
		case <-t.ctx.Done():
			t.canceled()
			return
		case <-tor.Closed():
			t.fail(errors.New("torrent closed"))
			return
		case <-ticker.C:
		}
	}
}

// addTarget adds a file (index > 0) or all files (index <= 0) to an active
// download task. It returns false when the task is no longer accepting work.
func (t *downloadTask) addTarget(index int) (bool, error) {
	t.mu.Lock()
	if t.state != DownloadQueued && t.state != DownloadDownloading {
		t.mu.Unlock()
		return false, nil
	}

	var added []DownloadFileMeta
	var downloadFile *DownloadFileMeta
	metaChanged := false
	if index <= 0 {
		if t.fileIDs != nil {
			for i := range t.files {
				if !t.fileIDs[t.files[i].Id] {
					t.total += t.files[i].Length
					t.downloaded += t.files[i].Downloaded
				}
			}
		}
		t.fileIDs = nil
		for _, f := range t.allFiles {
			if !t.hasFileLocked(f.Id) {
				t.addFileLocked(f)
				added = append(added, f)
			}
		}
		for i := range t.files {
			if !t.files[i].Selected {
				t.files[i].Selected = true
				metaChanged = true
			}
			if t.files[i].Paused {
				t.files[i].Paused = false
				metaChanged = true
			}
		}
		for i := range t.meta.Files {
			if !t.meta.Files[i].Selected {
				t.meta.Files[i].Selected = true
				metaChanged = true
			}
			if t.meta.Files[i].Paused {
				t.meta.Files[i].Paused = false
				metaChanged = true
			}
		}
	} else {
		var target *DownloadFileMeta
		for i := range t.allFiles {
			if t.allFiles[i].Id == index {
				target = &t.allFiles[i]
				break
			}
		}
		if target == nil {
			t.mu.Unlock()
			return false, fmt.Errorf("file with id %v not found", index)
		}
		wasTarget := t.fileIDs == nil || t.fileIDs[index]
		if t.fileIDs != nil {
			t.fileIDs[index] = true
		}
		if !t.hasFileLocked(index) {
			t.addFileLocked(*target)
			added = append(added, *target)
		} else {
			for i := range t.files {
				if t.files[i].Id != index {
					continue
				}
				if !t.files[i].Selected {
					t.files[i].Selected = true
					metaChanged = true
				}
				if t.files[i].Paused {
					t.files[i].Paused = false
					metaChanged = true
				}
				if !wasTarget {
					t.total += t.files[i].Length
					t.downloaded += t.files[i].Downloaded
				}
				break
			}
			for i := range t.meta.Files {
				if t.meta.Files[i].Id != index {
					continue
				}
				if !t.meta.Files[i].Selected {
					t.meta.Files[i].Selected = true
					metaChanged = true
				}
				if t.meta.Files[i].Paused {
					t.meta.Files[i].Paused = false
					metaChanged = true
				}
			}
		}
		downloadFile = target
	}
	tor := t.dlTorrent
	metaSnap := t.metaSnapshotLocked()
	t.mu.Unlock()

	if tor != nil {
		if index <= 0 {
			tor.DownloadAll()
		} else if downloadFile != nil {
			for _, f := range tor.Files() {
				if f.Path() == downloadFile.Path {
					f.Download()
					break
				}
			}
		}
	}
	reapplyWatchedPriorities(t.hash)
	for _, f := range added {
		log.TLogln("Download add:", t.hash, "file", f.Id, f.Path)
	}
	if metaChanged || len(added) > 0 {
		if err := saveDownloadMeta(metaSnap); err != nil {
			log.TLogln("Download meta save error:", t.hash, err)
		}
	}
	if len(added) > 0 {
		addedPaths := make([]string, 0, len(added))
		for _, f := range added {
			addedPaths = append(addedPaths, f.Path)
		}
		cleared := clearNewFileBoundaryPieces(t.hash, addedPaths, trackedPathsFromFiles(metaSnap.Files))
		if tor != nil {
			for _, p := range cleared {
				tor.Piece(p).UpdateCompletion()
			}
		}
	}
	// A file that becomes a target again may carry a corrupt boundary bit from
	// an earlier heal while its neighbour was untracked; audit it once more.
	// The reset runs after the metadata save so the audit sees the file as
	// tracked.
	if index <= 0 {
		t.mu.Lock()
		t.audited = make(map[string]bool)
		t.mu.Unlock()
	} else if downloadFile != nil {
		t.mu.Lock()
		if t.audited == nil {
			t.audited = make(map[string]bool)
		}
		delete(t.audited, downloadFile.Path)
		t.mu.Unlock()
	}
	return true, nil
}

func (t *downloadTask) hasFileLocked(id int) bool {
	for i := range t.files {
		if t.files[i].Id == id {
			return true
		}
	}
	return false
}

func (t *downloadTask) addFileLocked(f DownloadFileMeta) {
	if t.hasFileLocked(f.Id) {
		return
	}
	dl, complete := downloadedFileState(t.hash, f.Path, f.Length)
	f.Selected = true
	f.Paused = false
	t.files = append(t.files, DownloadFileStatus{
		Id:         f.Id,
		Path:       f.Path,
		Length:     f.Length,
		Downloaded: dl,
		Complete:   complete,
		Selected:   true,
	})
	t.meta.Files = append(t.meta.Files, f)
	t.total += f.Length
	t.downloaded += dl
}

func (t *downloadTask) metaSnapshotLocked() *DownloadMeta {
	cp := *t.meta
	cp.Files = append([]DownloadFileMeta(nil), t.meta.Files...)
	return &cp
}

func fileDownloaded(file *torrent.File) int64 {
	var done int64
	for _, ps := range file.State() {
		if ps.Complete {
			done += ps.Bytes
		}
	}
	return done
}

// syncTargetFilePieces keeps a target file's torrent state aligned with the
// download storage. Boundary pieces that can never be verified because they
// cross into an untracked torrent file are healed in storage, and pieces the
// storage lost are refreshed in the torrent's cache so they are requested
// again instead of leaving the task stuck at 100%.
func syncTargetFilePieces(tor *torrent.Torrent, hashHex string, file *torrent.File, relPath string) {
	if tor == nil || file == nil {
		return
	}
	if file.Priority() == torrent.PiecePriorityNone {
		file.Download()
	}
	active := make(map[string]bool)
	for _, f := range tor.Files() {
		if f.Priority() != torrent.PiecePriorityNone {
			active[filepath.ToSlash(f.Path())] = true
		}
	}
	for _, p := range healDownloadFileBoundaryPieces(hashHex, relPath, active) {
		tor.Piece(p).UpdateCompletion()
	}
	for _, p := range clearDownloadFilePiecesBeyondSize(hashHex, relPath) {
		tor.Piece(p).UpdateCompletion()
	}
	bits, pieceLen, ok := downloadStorageBitmap(hashHex)
	if !ok || pieceLen <= 0 {
		return
	}
	first := int(file.Offset() / pieceLen)
	for i, ps := range file.State() {
		p := first + i
		stored := p/8 < len(bits) && bits[p/8]&(1<<uint(p%8)) != 0
		if stored == ps.Complete {
			continue
		}
		tor.Piece(p).UpdateCompletion()
	}
}

// downloadTaskFileProgress combines verified storage bytes with bytes written
// for in-flight pieces. While the file is incomplete the reported progress is
// capped below its length so the UI cannot show 100% for a task that is still
// waiting on pieces.
func downloadTaskFileProgress(length, verified, written int64, complete, isTarget bool) (int64, bool) {
	done := verified
	if isTarget {
		if written > 0 {
			done += written
			if done > length {
				done = length
			}
		}
		if !complete && length > 0 && done >= length {
			done = length - 1
		}
	}
	return done, complete
}

func (t *downloadTask) setDLTorrent(tor *torrent.Torrent) {
	t.mu.Lock()
	t.dlTorrent = tor
	t.mu.Unlock()
}

func (t *downloadTask) getDLTorrent() *torrent.Torrent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dlTorrent
}

// dlStreams tracks active streams reading from the download client's torrents.
// A finished download task must not drop its torrent while a stream is still
// reading from it: Drop closes the storage and the reader fails mid-response.
// owned holds torrents owned by an active download task; pending holds torrents
// that were dropped while streams were still reading and must be dropped when
// the last reader releases.
var dlStreams = struct {
	mu      sync.Mutex
	counts  map[string]int
	pending map[string]*torrent.Torrent
	owned   map[string]*torrent.Torrent
}{
	counts:  make(map[string]int),
	pending: make(map[string]*torrent.Torrent),
	owned:   make(map[string]*torrent.Torrent),
}

// addOwnedDownloadTorrent adds the torrent to the download client and marks it
// as owned by the active download task under the same lock, so a concurrent
// releaseDownloadStream cannot drop it between AddTorrentSpec and ownership.
func addOwnedDownloadTorrent(client *torrent.Client, hashHex string, spec *torrent.TorrentSpec) (*torrent.Torrent, error) {
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	tor, _, err := client.AddTorrentSpec(spec)
	if err != nil {
		return nil, err
	}
	dlStreams.owned[hashHex] = tor
	if dlStreams.pending[hashHex] == tor {
		delete(dlStreams.pending, hashHex)
	}
	return tor, nil
}

func unmarkDownloadTorrentOwned(hashHex string, tor *torrent.Torrent) {
	dlStreams.mu.Lock()
	if dlStreams.owned[hashHex] == tor {
		delete(dlStreams.owned, hashHex)
	}
	dlStreams.mu.Unlock()
}

// retainActiveDownloadTorrent pins the torrent owned by an active download task
// for a reader. It returns false when no task owns the hash.
func retainActiveDownloadTorrent(hashHex string) (*torrent.Torrent, bool) {
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	tor := dlStreams.owned[hashHex]
	if tor == nil {
		return nil, false
	}
	dlStreams.counts[hashHex]++
	return tor, true
}

// acquireDownloadTorrentForFile returns the download client's torrent for a file
// managed by the download system, so preload and streaming read already
// verified pieces from disk instead of fetching them again through the main
// client. It returns (nil, nil, nil) when the file is not managed by the
// download system. The returned release function must be called when done.
func acquireDownloadTorrentForFile(hashHex string, fileID int, filePath string) (*torrent.Torrent, func(), error) {
	if tor, ok := retainActiveDownloadTorrent(hashHex); ok {
		return tor, func() { releaseDownloadStream(hashHex) }, nil
	}
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil || len(meta.InfoBytes) == 0 {
		return nil, nil, nil
	}
	managed := false
	for _, f := range meta.Files {
		if f.Id == fileID || f.Path == filePath {
			managed = true
			break
		}
	}
	if !managed {
		return nil, nil, nil
	}
	client, err := getDownloadClient()
	if err != nil {
		return nil, nil, err
	}
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	spec := &torrent.TorrentSpec{
		InfoHash:    hash,
		InfoBytes:   meta.InfoBytes,
		DisplayName: meta.Name,
		Trackers:    meta.Trackers,
	}
	dlStreams.mu.Lock()
	tor, _, err := client.AddTorrentSpec(spec)
	if err != nil {
		dlStreams.mu.Unlock()
		return nil, nil, err
	}
	if dlStreams.owned[hashHex] != tor {
		dlStreams.pending[hashHex] = tor
	}
	dlStreams.counts[hashHex]++
	dlStreams.mu.Unlock()

	select {
	case <-tor.GotInfo():
	case <-tor.Closed():
		releaseDownloadStream(hashHex)
		return nil, nil, errors.New("torrent closed")
	case <-time.After(10 * time.Second):
		releaseDownloadStream(hashHex)
		return nil, nil, errors.New("torrent info timeout")
	}
	return tor, func() { releaseDownloadStream(hashHex) }, nil
}

func retainDownloadStream(hashHex string) {
	dlStreams.mu.Lock()
	dlStreams.counts[hashHex]++
	dlStreams.mu.Unlock()
}

func releaseDownloadStream(hashHex string) {
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	if dlStreams.counts[hashHex] > 0 {
		dlStreams.counts[hashHex]--
	}
	if dlStreams.counts[hashHex] > 0 {
		return
	}
	delete(dlStreams.counts, hashHex)
	tor := dlStreams.pending[hashHex]
	delete(dlStreams.pending, hashHex)
	if tor != nil && dlStreams.owned[hashHex] != tor {
		tor.Drop()
	}
}

func dropDownloadTorrent(hashHex string, tor *torrent.Torrent) {
	if tor == nil {
		return
	}
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	if dlStreams.counts[hashHex] > 0 {
		dlStreams.pending[hashHex] = tor
		return
	}
	tor.Drop()
}

func cancelPendingDrop(hashHex string, tor *torrent.Torrent) {
	dlStreams.mu.Lock()
	if dlStreams.pending[hashHex] == tor {
		delete(dlStreams.pending, hashHex)
	}
	dlStreams.mu.Unlock()
}

func forceDropDownloadTorrent(hashHex string) {
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	tor := dlStreams.pending[hashHex]
	delete(dlStreams.pending, hashHex)
	if tor != nil {
		tor.Drop()
	}
}

// downloadTorrentForHash returns the download client's torrent for the hash,
// preferring the one owned by an active task.
func downloadTorrentForHash(hashHex string) *torrent.Torrent {
	dlStreams.mu.Lock()
	defer dlStreams.mu.Unlock()
	if tor := dlStreams.owned[hashHex]; tor != nil {
		return tor
	}
	return dlStreams.pending[hashHex]
}

var watchedFiles = struct {
	mu     sync.Mutex
	counts map[string]int
}{counts: make(map[string]int)}

func watchedFileKey(hashHex, path string) string {
	return hashHex + "/" + path
}

// watchFileRef increments the watch count for a file and reports whether this
// is the first reader.
func watchFileRef(hashHex, path string) bool {
	key := watchedFileKey(hashHex, path)
	watchedFiles.mu.Lock()
	defer watchedFiles.mu.Unlock()
	watchedFiles.counts[key]++
	return watchedFiles.counts[key] == 1
}

// unwatchFileRef decrements the watch count for a file and reports whether the
// last reader closed.
func unwatchFileRef(hashHex, path string) bool {
	key := watchedFileKey(hashHex, path)
	watchedFiles.mu.Lock()
	defer watchedFiles.mu.Unlock()
	if watchedFiles.counts[key] > 0 {
		watchedFiles.counts[key]--
	}
	if watchedFiles.counts[key] > 0 {
		return false
	}
	delete(watchedFiles.counts, key)
	return true
}

func watchedPaths(hashHex string) []string {
	prefix := hashHex + "/"
	watchedFiles.mu.Lock()
	defer watchedFiles.mu.Unlock()
	var paths []string
	for key, n := range watchedFiles.counts {
		if n > 0 && strings.HasPrefix(key, prefix) {
			paths = append(paths, strings.TrimPrefix(key, prefix))
		}
	}
	return paths
}

// isWatchedPath reports whether any active reader (download-client stream or
// disk-served download stream) currently holds the file.
func isWatchedPath(hashHex, path string) bool {
	watchedFiles.mu.Lock()
	defer watchedFiles.mu.Unlock()
	return watchedFiles.counts[watchedFileKey(hashHex, path)] > 0
}

// watchDownloadFile raises the priority of a file streamed through the download
// client and tracks concurrent readers of the same file.
func watchDownloadFile(hashHex string, file *torrent.File) {
	watchFileRef(hashHex, file.Path())
	file.SetPriority(torrent.PiecePriorityHigh)
}

// unwatchDownloadFile releases one reader's claim on a file. When the last
// reader closes, the file returns to Normal if it is a target of the active
// download task, or None otherwise.
func unwatchDownloadFile(hashHex string, file *torrent.File) {
	if !unwatchFileRef(hashHex, file.Path()) {
		return
	}
	if downloadFileIsTarget(hashHex, file.Path()) {
		file.SetPriority(torrent.PiecePriorityNormal)
	} else {
		file.SetPriority(torrent.PiecePriorityNone)
	}
}

// downloadFileIsTarget reports whether the file is a target of the active
// download task for the hash.
func downloadFileIsTarget(hashHex, path string) bool {
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task == nil {
		return false
	}
	return task.isTargetPath(path)
}

func (t *downloadTask) isTargetPath(path string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.files {
		if t.files[i].Path != path {
			continue
		}
		return t.fileIDs == nil || t.fileIDs[t.files[i].Id]
	}
	return false
}

// reapplyWatchedPriorities restores High priority for files that are currently
// being watched after a download operation reset their priority to Normal.
func reapplyWatchedPriorities(hashHex string) {
	paths := watchedPaths(hashHex)
	if len(paths) == 0 {
		return
	}
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task == nil {
		return
	}
	tor := task.getDLTorrent()
	if tor == nil {
		return
	}
	for _, f := range tor.Files() {
		for _, p := range paths {
			if f.Path() == p {
				f.SetPriority(torrent.PiecePriorityHigh)
				break
			}
		}
	}
}

// nextSpeed derives the per-second speed from a cumulative byte counter. The
// first sample only establishes the baseline so a torrent that appears mid-task
// does not report its whole lifetime total as one second of speed.
func nextSpeed(cur, last int64, haveLast bool) (speed float64, nextLast int64, nextHaveLast bool) {
	if !haveLast {
		return 0, cur, true
	}
	delta := cur - last
	if delta < 0 {
		delta = 0
	}
	return float64(delta), cur, true
}

func (t *downloadTask) speedLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last int64
	haveLast := false
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			tor := t.getDLTorrent()
			if tor == nil {
				t.mu.Lock()
				t.speed = 0
				t.mu.Unlock()
				last = 0
				haveLast = false
				continue
			}
			// Stats locks the client, so read it outside t.mu.
			stats := tor.Stats()
			cur := stats.BytesReadUsefulData.Int64()
			speed, nextLast, nextHaveLast := nextSpeed(cur, last, haveLast)
			last = nextLast
			haveLast = nextHaveLast
			t.mu.Lock()
			t.speed = speed
			t.mu.Unlock()
		}
	}
}

func (t *downloadTask) setState(s DownloadState) {
	t.mu.Lock()
	t.state = s
	t.mu.Unlock()
}

func (t *downloadTask) fail(err error) {
	t.mu.Lock()
	t.state = DownloadError
	t.errMsg = err.Error()
	t.finished = time.Now().Unix()
	t.speed = 0
	t.mu.Unlock()
	log.TLogln("Download error:", t.hash, err)
}

func (t *downloadTask) canceled() {
	t.mu.Lock()
	t.state = DownloadCanceled
	t.finished = time.Now().Unix()
	t.speed = 0
	t.mu.Unlock()
	log.TLogln("Download canceled:", t.hash)
}

func (t *downloadTask) Status() *DownloadStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := &DownloadStatus{
		Hash:       t.hash,
		Name:       t.name,
		Title:      t.title,
		State:      t.state,
		Error:      t.errMsg,
		Total:      t.total,
		Downloaded: t.downloaded,
		Speed:      t.speed,
		Path:       downloadDirForHash(t.hash),
		Started:    t.started,
		Finished:   t.finished,
	}
	if t.dlTorrent != nil {
		stats := t.dlTorrent.Stats()
		st.Peers = stats.ActivePeers
		st.TotalPeers = stats.TotalPeers
		st.Seeds = stats.ConnectedSeeders
	}
	st.Files = append([]DownloadFileStatus(nil), t.files...)
	for i := range st.Files {
		st.Files[i].InUse = isWatchedPath(t.hash, st.Files[i].Path)
	}
	return st
}

func statusFromMeta(meta *DownloadMeta) *DownloadStatus {
	st := &DownloadStatus{
		Hash:    meta.Hash,
		Name:    meta.Name,
		Title:   meta.Title,
		Path:    downloadDirForHash(meta.Hash),
		Started: meta.Created,
	}
	allComplete := len(meta.Files) > 0
	hasSelectedIncomplete := false
	for _, f := range meta.Files {
		dl, complete := downloadedFileState(meta.Hash, f.Path, f.Length)
		st.Files = append(st.Files, DownloadFileStatus{
			Id:         f.Id,
			Path:       f.Path,
			Length:     f.Length,
			Downloaded: dl,
			Complete:   complete,
			Selected:   f.Selected,
			Paused:     f.Paused,
			InUse:      isWatchedPath(meta.Hash, f.Path),
		})
		st.Total += f.Length
		st.Downloaded += dl
		if !complete {
			allComplete = false
			if f.Selected {
				hasSelectedIncomplete = true
			}
		}
	}
	if allComplete {
		st.State = DownloadDone
	} else if hasSelectedIncomplete {
		st.State = DownloadPaused
	} else {
		st.State = DownloadPartial
	}
	for i := range st.Files {
		f := &st.Files[i]
		f.Paused = !f.Complete && (f.Paused || (st.State == DownloadPaused && f.Selected))
	}
	return st
}

// GetDownloadStatus returns the status of an active download or of files saved
// on disk by a previous download.
func GetDownloadStatus(hashHex string) (*DownloadStatus, bool) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, false
	}
	hashHex = hash.HexString()
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task != nil {
		return task.Status(), true
	}
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return nil, false
	}
	return statusFromMeta(meta), true
}

// ListDownloads returns active downloads and downloads found on disk.
func ListDownloads() []*DownloadStatus {
	var list []*DownloadStatus
	seen := make(map[string]bool)
	downloads.mu.Lock()
	for hash, task := range downloads.tasks {
		list = append(list, task.Status())
		seen[hash] = true
	}
	downloads.mu.Unlock()

	entries, err := os.ReadDir(settings.DownloadDir())
	if err == nil {
		for _, e := range entries {
			if !e.IsDir() || seen[e.Name()] {
				continue
			}
			meta, err := LoadDownloadMeta(e.Name())
			if err != nil || meta == nil {
				continue
			}
			list = append(list, statusFromMeta(meta))
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Started > list[j].Started })
	return list
}

// CancelDownload stops an active download. Partial files are kept so the
// download can be resumed later.
func CancelDownload(hashHex string) bool {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return false
	}
	downloads.mu.Lock()
	task := downloads.tasks[hash.HexString()]
	downloads.mu.Unlock()
	if task == nil {
		return false
	}
	task.cancel()
	return true
}

// PauseDownload pauses an active download. The task is canceled so its torrent
// is dropped and the partial files stay on disk, but selected incomplete files
// are marked paused so the UI can resume them and statusFromMeta reports the
// download as paused instead of canceled. Pausing an already inactive download
// returns its persisted status.
func PauseDownload(hashHex string) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task == nil {
		if meta, err := LoadDownloadMeta(hashHex); err == nil && meta != nil {
			return statusFromMeta(meta), nil
		}
		return nil, errors.New("download not found")
	}

	task.mu.Lock()
	for i := range task.meta.Files {
		f := &task.meta.Files[i]
		_, complete := downloadedFileState(hashHex, f.Path, f.Length)
		f.Paused = f.Selected && !complete
	}
	for i := range task.files {
		fs := &task.files[i]
		_, complete := downloadedFileState(hashHex, fs.Path, fs.Length)
		fs.Paused = fs.Selected && !complete
	}
	metaSnap := task.metaSnapshotLocked()
	task.mu.Unlock()

	if err := saveDownloadMeta(metaSnap); err != nil {
		log.TLogln("Download meta save error:", task.hash, err)
	}
	if task.cancel != nil {
		task.cancel()
	}
	if task.done != nil {
		select {
		case <-task.done:
		case <-time.After(10 * time.Second):
		}
	}
	if st, ok := GetDownloadStatus(hashHex); ok {
		downloads.mu.Lock()
		active := downloads.tasks[hashHex] == task
		downloads.mu.Unlock()
		if !active {
			return st, nil
		}
	}
	return statusFromMeta(metaSnap), nil
}

// StopDownloadFile stops downloading one file of an active task without
// canceling the others. The partial file and its pieces stay on disk.
func StopDownloadFile(hashHex string, index int) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task == nil {
		return nil, errors.New("download not found")
	}

	task.mu.Lock()
	wasTarget := task.fileIDs == nil || task.fileIDs[index]
	if task.fileIDs == nil {
		ids := make(map[int]bool, len(task.files))
		for i := range task.files {
			if task.files[i].Id != index {
				ids[task.files[i].Id] = true
			}
		}
		task.fileIDs = ids
	} else {
		delete(task.fileIDs, index)
	}
	var path string
	for i := range task.files {
		if task.files[i].Id == index {
			task.files[i].Selected = false
			task.files[i].Paused = false
			path = task.files[i].Path
			if wasTarget {
				task.total -= task.files[i].Length
				task.downloaded -= task.files[i].Downloaded
			}
			break
		}
	}
	for i := range task.meta.Files {
		if task.meta.Files[i].Id == index {
			task.meta.Files[i].Selected = false
			task.meta.Files[i].Paused = false
			if path == "" {
				path = task.meta.Files[i].Path
			}
			break
		}
	}
	tor := task.dlTorrent
	metaSnap := task.metaSnapshotLocked()
	task.mu.Unlock()

	if err := saveDownloadMeta(metaSnap); err != nil {
		log.TLogln("Download meta save error:", task.hash, err)
	}
	if tor != nil && path != "" {
		for _, f := range tor.Files() {
			if f.Path() == path {
				f.SetPriority(torrent.PiecePriorityNone)
				break
			}
		}
	}
	return task.Status(), nil
}

// PauseDownloadFile stops downloading one file of an active task while keeping
// it selected, so it is reported as paused (not stopped) and a later
// start(index) resumes it. The partial file and its pieces stay on disk.
func PauseDownloadFile(hashHex string, index int) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task == nil {
		return nil, errors.New("download not found")
	}

	task.mu.Lock()
	exists := false
	for i := range task.files {
		if task.files[i].Id == index {
			exists = true
			break
		}
	}
	if !exists {
		for i := range task.meta.Files {
			if task.meta.Files[i].Id == index {
				exists = true
				break
			}
		}
	}
	if !exists {
		task.mu.Unlock()
		return nil, fmt.Errorf("file with id %v not found", index)
	}
	wasTarget := task.fileIDs == nil || task.fileIDs[index]
	if task.fileIDs == nil {
		ids := make(map[int]bool, len(task.files))
		for i := range task.files {
			if task.files[i].Id != index {
				ids[task.files[i].Id] = true
			}
		}
		task.fileIDs = ids
	} else {
		delete(task.fileIDs, index)
	}
	var path string
	for i := range task.files {
		if task.files[i].Id == index {
			task.files[i].Selected = true
			task.files[i].Paused = true
			path = task.files[i].Path
			if wasTarget {
				task.total -= task.files[i].Length
				task.downloaded -= task.files[i].Downloaded
			}
			break
		}
	}
	for i := range task.meta.Files {
		if task.meta.Files[i].Id == index {
			task.meta.Files[i].Selected = true
			task.meta.Files[i].Paused = true
			if path == "" {
				path = task.meta.Files[i].Path
			}
			break
		}
	}
	tor := task.dlTorrent
	metaSnap := task.metaSnapshotLocked()
	task.mu.Unlock()

	if err := saveDownloadMeta(metaSnap); err != nil {
		log.TLogln("Download meta save error:", task.hash, err)
	}
	if tor != nil && path != "" {
		for _, f := range tor.Files() {
			if f.Path() == path {
				f.SetPriority(torrent.PiecePriorityNone)
				break
			}
		}
	}
	return task.Status(), nil
}

// RemoveDownloadFile removes one file from a download: it stops the file if it
// is active, clears its piece bits, deletes it from disk and drops it from the
// metadata. When the last file is removed the whole download directory is
// deleted and the returned status is nil.
func RemoveDownloadFile(hashHex string, index int) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()
	meta, err := LoadDownloadMeta(hashHex)
	if err != nil || meta == nil {
		return nil, errors.New("download not found")
	}
	fm := downloadMetaFile(meta, index)
	if fm == nil {
		return nil, fmt.Errorf("file with id %v not found", index)
	}
	relPath := fm.Path

	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task != nil {
		task.mu.Lock()
		wasTarget := task.fileIDs == nil || task.fileIDs[index]
		if task.fileIDs == nil {
			ids := make(map[int]bool, len(task.files))
			for i := range task.files {
				if task.files[i].Id != index {
					ids[task.files[i].Id] = true
				}
			}
			task.fileIDs = ids
		} else {
			delete(task.fileIDs, index)
		}
		files := task.files[:0]
		for _, f := range task.files {
			if f.Id == index {
				if wasTarget {
					task.total -= f.Length
					task.downloaded -= f.Downloaded
				}
				continue
			}
			files = append(files, f)
		}
		task.files = files
		metaFiles := task.meta.Files[:0]
		for _, f := range task.meta.Files {
			if f.Id != index {
				metaFiles = append(metaFiles, f)
			}
		}
		task.meta.Files = metaFiles
		tor := task.dlTorrent
		metaSnap := task.metaSnapshotLocked()
		task.mu.Unlock()

		if err := saveDownloadMeta(metaSnap); err != nil {
			log.TLogln("Download meta save error:", task.hash, err)
		}
		if tor != nil {
			clearDownloadTorrentFilePriority(tor, relPath)
		}
		meta = metaSnap
	} else {
		metaFiles := meta.Files[:0]
		for _, f := range meta.Files {
			if f.Id != index {
				metaFiles = append(metaFiles, f)
			}
		}
		meta.Files = metaFiles
		if err := saveDownloadMeta(meta); err != nil {
			return nil, err
		}
	}

	// Also stop a pending stream torrent and every storage impl for this hash:
	// the active task's impl may not be the one in downloadStorages anymore.
	clearDownloadTorrentFilePriority(downloadTorrentForHash(hashHex), relPath)
	cleared := clearDownloadFilePieces(hashHex, relPath)
	if tor := downloadTorrentForHash(hashHex); tor != nil {
		for _, p := range cleared {
			tor.Piece(p).UpdateCompletion()
		}
	}
	if len(meta.Files) == 0 {
		// RemoveAll also deletes this file's bytes; a locked directory is
		// retried in the background.
		removeDownloadDirWithRetry(hashHex)
		return nil, nil
	}
	removeDownloadFileWithRetry(hashHex, relPath)
	if st, ok := GetDownloadStatus(hashHex); ok {
		return st, nil
	}
	return statusFromMeta(meta), nil
}

// Retry timing for physical removal. Package vars so tests can shrink them
// instead of waiting on real sleeps or filesystem locks.
var (
	downloadRemoveAttempts   = 5
	downloadRemoveRetryDelay = 200 * time.Millisecond
	downloadRemoveBgInterval = 2 * time.Second
	downloadRemoveBgTimeout  = 2 * time.Minute
	downloadRemoveFileFn     = os.Remove
	downloadRemoveAllFn      = os.RemoveAll
)

// downloadRemovePending dedups background removal retries by hash and path so
// repeated failures do not stack goroutines.
var downloadRemovePending = struct {
	sync.Mutex
	m map[string]bool
}{m: make(map[string]bool)}

// removeDownloadFileWithRetry deletes one file's bytes from disk after its
// storage handle was closed. A transient Windows sharing violation is retried
// briefly, then in the background, so the file cannot become an orphan that
// metadata and UI no longer know about.
func removeDownloadFileWithRetry(hashHex, relPath string) error {
	full, err := downloadFilePath(hashHex, relPath)
	if err != nil {
		log.TLogln("Download remove file path error:", hashHex, relPath, err)
		return err
	}
	return removeDownloadPathWithRetry(hashHex, full, downloadRemoveFileFn, "file")
}

// removeDownloadDirWithRetry deletes a download directory after its last file
// was removed, with the same retries as single file removal.
func removeDownloadDirWithRetry(hashHex string) error {
	return removeDownloadPathWithRetry(hashHex, downloadDirForHash(hashHex), downloadRemoveAllFn, "dir")
}

// clearDownloadTorrentFilePriority sets a torrent file to PiecePriorityNone so
// no new piece requests are scheduled for a file that is being removed.
func clearDownloadTorrentFilePriority(tor *torrent.Torrent, relPath string) {
	if tor == nil || relPath == "" {
		return
	}
	rel := filepath.ToSlash(relPath)
	for _, f := range tor.Files() {
		if filepath.ToSlash(f.Path()) == rel {
			f.SetPriority(torrent.PiecePriorityNone)
			break
		}
	}
}

func clearAllDownloadTorrentPriorities(hashHex string) {
	tor := downloadTorrentForHash(hashHex)
	if tor == nil {
		return
	}
	for _, f := range tor.Files() {
		f.SetPriority(torrent.PiecePriorityNone)
	}
}

// releaseDownloadRemoveTarget releases anything TorrServer itself may still
// hold on the path about to be removed: storage handles in every impl for the
// hash and piece priorities of the live torrent. Retrying os.Remove without
// this can spin forever on a Windows sharing violation caused by our own handle.
func releaseDownloadRemoveTarget(hashHex, target, kind string) {
	rel := ""
	if kind == "file" {
		if r, err := filepath.Rel(downloadDirForHash(hashHex), target); err == nil &&
			r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			rel = filepath.ToSlash(r)
		}
	}
	if rel != "" {
		closeDownloadFileHandles(hashHex, rel)
		clearDownloadTorrentFilePriority(downloadTorrentForHash(hashHex), rel)
		return
	}
	closeAllDownloadFileHandles(hashHex)
	clearAllDownloadTorrentPriorities(hashHex)
}

func removeDownloadPathWithRetry(hashHex, target string, remove func(string) error, kind string) error {
	releaseDownloadRemoveTarget(hashHex, target, kind)
	attempts := downloadRemoveAttempts
	if attempts < 1 {
		attempts = 1
	}
	err := removePathWithRetry(target, remove, attempts, downloadRemoveRetryDelay)
	if err == nil {
		return nil
	}
	log.TLogln("Download remove "+kind+" error:", hashHex, target, err)
	scheduleDownloadRemoveRetry(hashHex, target, remove, kind)
	return err
}

func removePathWithRetry(target string, remove func(string) error, attempts int, delay time.Duration) error {
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 && delay > 0 {
			time.Sleep(delay)
		}
		err = remove(target)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
	}
	return err
}

func scheduleDownloadRemoveRetry(hashHex, target string, remove func(string) error, kind string) {
	interval := downloadRemoveBgInterval
	timeout := downloadRemoveBgTimeout
	if interval <= 0 || timeout <= 0 {
		return
	}
	key := hashHex + "\x00" + filepath.Clean(target)
	downloadRemovePending.Lock()
	if downloadRemovePending.m[key] {
		downloadRemovePending.Unlock()
		return
	}
	downloadRemovePending.m[key] = true
	downloadRemovePending.Unlock()
	go func() {
		defer func() {
			downloadRemovePending.Lock()
			delete(downloadRemovePending.m, key)
			downloadRemovePending.Unlock()
		}()
		deadline := time.Now().Add(timeout)
		for {
			if _, err := os.Stat(target); os.IsNotExist(err) {
				return
			}
			releaseDownloadRemoveTarget(hashHex, target, kind)
			if err := remove(target); err == nil || os.IsNotExist(err) {
				return
			}
			if !time.Now().Before(deadline) {
				log.TLogln("Download remove "+kind+" retry gave up:", hashHex, target)
				return
			}
			time.Sleep(interval)
		}
	}()
}

// RemoveDownload cancels an active download and deletes its files from disk.
func RemoveDownload(hashHex string) error {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()
	downloads.mu.Lock()
	task := downloads.tasks[hashHex]
	downloads.mu.Unlock()
	if task != nil {
		task.cancel()
		select {
		case <-task.done:
		case <-time.After(10 * time.Second):
		}
	}
	// A stream may still hold the torrent pending a deferred drop; drop it now
	// so the storage releases the files before they are removed (Windows locks).
	forceDropDownloadTorrent(hashHex)
	return os.RemoveAll(downloadDirForHash(hashHex))
}
