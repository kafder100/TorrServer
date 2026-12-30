package torr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/anacrolix/torrent"

	"server/log"
	"server/settings"
	"server/torr/state"
	"server/torr/utils"
)

type DownloadState string

const (
	DownloadQueued      DownloadState = "queued"
	DownloadDownloading DownloadState = "downloading"
	DownloadDone        DownloadState = "done"
	DownloadError       DownloadState = "error"
	DownloadCanceled    DownloadState = "canceled"
	DownloadPartial     DownloadState = "partial"
)

type DownloadFileStatus struct {
	Id         int    `json:"id"`
	Path       string `json:"path"`
	Length     int64  `json:"length"`
	Downloaded int64  `json:"downloaded"`
	Complete   bool   `json:"complete"`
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
	fileIDs    map[int]bool // nil = all files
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
	cfg.Seed = false
	cfg.NoUpload = true
	cfg.DisableAcceptRateLimiting = true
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
// to the download directory. It returns immediately; progress is reported by
// GetDownloadStatus / ListDownloads.
func StartDownload(hashHex string, index int) (*DownloadStatus, error) {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil, fmt.Errorf("invalid hash %q", hashHex)
	}
	hashHex = hash.HexString()

	downloads.mu.Lock()
	if task, ok := downloads.tasks[hashHex]; ok {
		downloads.mu.Unlock()
		return task.Status(), nil
	}
	downloads.mu.Unlock()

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
	var targetIDs map[int]bool
	if index > 0 {
		found := false
		for _, f := range st.FileStats {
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

	ctx, cancel := context.WithCancel(context.Background())
	task := &downloadTask{
		hash:    hashHex,
		name:    meta.Name,
		title:   meta.Title,
		meta:    meta,
		fileIDs: targetIDs,
		state:   DownloadQueued,
		started: started,
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	for _, f := range st.FileStats {
		if targetIDs != nil && !targetIDs[f.Id] {
			continue
		}
		task.files = append(task.files, DownloadFileStatus{
			Id:     f.Id,
			Path:   f.Path,
			Length: f.Length,
		})
		task.total += f.Length
		meta.Files = append(meta.Files, DownloadFileMeta{Id: f.Id, Path: f.Path, Length: f.Length})
	}
	for i := range task.files {
		dl, complete := downloadedFileState(hashHex, task.files[i].Path, task.files[i].Length)
		task.files[i].Downloaded = dl
		task.files[i].Complete = complete
		task.downloaded += dl
	}

	downloads.mu.Lock()
	if existing, ok := downloads.tasks[hashHex]; ok {
		downloads.mu.Unlock()
		cancel()
		return existing.Status(), nil
	}
	downloads.tasks[hashHex] = task
	downloads.mu.Unlock()

	go task.run()
	return task.Status(), nil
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

	if err := saveDownloadMeta(t.meta); err != nil {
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
		InfoBytes:   t.meta.InfoBytes,
		DisplayName: t.meta.Name,
		Trackers:    t.meta.Trackers,
	}
	tor, _, err := client.AddTorrentSpec(spec)
	if err != nil {
		t.fail(err)
		return
	}
	defer func() {
		t.setDLTorrent(nil)
		tor.Drop()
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
	t.setDLTorrent(tor)

	torFiles := tor.Files()
	targets := make([]*torrent.File, len(t.files))
	for i := range t.files {
		var file *torrent.File
		for _, f := range torFiles {
			if f.Path() == t.files[i].Path {
				file = f
				break
			}
		}
		if file == nil {
			t.fail(fmt.Errorf("file %q not found in torrent", t.files[i].Path))
			return
		}
		targets[i] = file
	}
	if t.fileIDs == nil {
		tor.DownloadAll()
	} else {
		for _, f := range targets {
			f.Download()
		}
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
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
		allComplete := true
		for i, file := range targets {
			done := fileDownloaded(file)
			complete := done >= file.Length()
			t.setFileProgress(i, done, complete)
			if !complete {
				allComplete = false
			}
		}
		if allComplete {
			t.finish()
			return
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

func fileDownloaded(file *torrent.File) int64 {
	var done int64
	for _, ps := range file.State() {
		if ps.Complete {
			done += ps.Bytes
		}
	}
	return done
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

// activeDownloadTorrent returns the download client's torrent for an active
// full download, so streaming can use its direct-to-disk storage and prioritize
// pieces around the playback position.
func activeDownloadTorrent(hashHex string) *torrent.Torrent {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return nil
	}
	downloads.mu.Lock()
	task := downloads.tasks[hash.HexString()]
	downloads.mu.Unlock()
	if task == nil {
		return nil
	}
	return task.getDLTorrent()
}

func (t *downloadTask) setFileProgress(i int, downloaded int64, complete bool) {
	t.mu.Lock()
	old := t.files[i].Downloaded
	t.files[i].Downloaded = downloaded
	t.files[i].Complete = complete
	t.downloaded += downloaded - old
	t.mu.Unlock()
}

func (t *downloadTask) speedLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	t.mu.Lock()
	last := t.downloaded
	t.mu.Unlock()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			t.mu.Lock()
			cur := t.downloaded
			t.speed = float64(cur - last)
			last = cur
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

func (t *downloadTask) finish() {
	t.mu.Lock()
	t.state = DownloadDone
	t.finished = time.Now().Unix()
	t.speed = 0
	t.mu.Unlock()
	log.TLogln("Download done:", t.hash)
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
	st.Files = append([]DownloadFileStatus(nil), t.files...)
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
	for _, f := range meta.Files {
		dl, complete := downloadedFileState(meta.Hash, f.Path, f.Length)
		st.Files = append(st.Files, DownloadFileStatus{
			Id:         f.Id,
			Path:       f.Path,
			Length:     f.Length,
			Downloaded: dl,
			Complete:   complete,
		})
		st.Total += f.Length
		st.Downloaded += dl
		if !complete {
			allComplete = false
		}
	}
	if allComplete {
		st.State = DownloadDone
	} else {
		st.State = DownloadPartial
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
	return os.RemoveAll(downloadDirForHash(hashHex))
}
