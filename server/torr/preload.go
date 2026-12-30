package torr

import (
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"server/ffprobe"

	"server/log"
	"server/settings"
	"server/torr/state"
	utils2 "server/utils"

	"github.com/anacrolix/torrent"
)

func (t *Torrent) Preload(index int, size int64) {
	if IsFileDownloaded(t.Hash().HexString(), index) {
		log.TLogln("Preload skipped, file already downloaded:", t.Hash().HexString(), index)
		return
	}
	if size <= 0 {
		return
	}
	t.PreloadSize = size

	if t.Stat == state.TorrentGettingInfo {
		if !t.WaitInfo() {
			return
		}
		// wait change status
		time.Sleep(100 * time.Millisecond)
	}

	t.muTorrent.Lock()
	if t.Stat != state.TorrentWorking || t.Torrent == nil {
		t.muTorrent.Unlock()
		return
	}
	// drop() (Close, "drop all torrents" in SetSettings) sets t.Torrent to nil at any moment,
	// and "drop all torrents" leaves Stat as is. Use only this pointer below: it stays valid after Drop.
	torrent := t.Torrent
	t.Stat = state.TorrentPreload
	t.preloadDownloadBytes = 0
	t.muTorrent.Unlock()

	defer func() {
		t.muTorrent.Lock()
		if t.Stat == state.TorrentPreload {
			t.Stat = state.TorrentWorking
		}
		t.preloadDownload = false
		t.muTorrent.Unlock()
		// Очистка по окончании прелоада
		t.BitRate = ""
		t.DurationSeconds = 0
	}()

	file := t.findFileIndex(torrent, index)
	if file == nil {
		file = torrent.Files()[0]
	}

	// Files managed by the download system are read through the download
	// client: its storage already holds the verified pieces on disk, so preload
	// does not fetch them again through the main client's RAM cache.
	useDownload := false
	hashHex := t.Hash().HexString()
	if dlTor, release, err := acquireDownloadTorrentForFile(hashHex, index, file.Path()); err != nil {
		log.TLogln("Preload download acquire error:", hashHex, err)
	} else if dlTor != nil {
		if dlFile := t.findFileIndex(dlTor, index); dlFile != nil {
			torrent = dlTor
			file = dlFile
			useDownload = true
			defer release()
		} else {
			release()
		}
	}
	if useDownload {
		t.muTorrent.Lock()
		t.preloadDownload = true
		t.muTorrent.Unlock()
	}

	if size > file.Length() {
		size = file.Length()
	}

	if torrent.Info() == nil {
		return
	}

	timeout := time.Second * time.Duration(settings.BTsets.TorrentDisconnectTimeout)
	if timeout > time.Minute {
		timeout = time.Minute
	}

	// Create a stop channel for the logging goroutine
	logStopChan := make(chan struct{})
	defer close(logStopChan) // Ensure logging stops when function returns

	// The download client writes straight to disk, so its progress is counted
	// from the bytes read here instead of the torrstor cache.
	var preloadedBytes atomic.Int64
	// The log goroutine ticks once per second; a fast preload can finish before
	// it runs, so publish the final progress before returning.
	defer func() {
		if useDownload {
			preloaded := preloadedBytes.Load()
			t.muTorrent.Lock()
			t.PreloadedBytes = preloaded
			t.preloadDownloadBytes = preloaded
			t.muTorrent.Unlock()
		}
	}()

	// Запуск лога в отдельном потоке
	go func(stopChan <-chan struct{}) {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		var lastBytes int64
		var lastTime time.Time
		haveLast := false

		for {
			select {
			case <-ticker.C:
				t.muTorrent.Lock()
				stat := t.Stat
				preloadDownload := t.preloadDownload
				preloaded := t.PreloadedBytes
				preloadSize := t.PreloadSize
				downloadSpeed := t.DownloadSpeed
				t.muTorrent.Unlock()

				if stat != state.TorrentPreload {
					return
				}
				if preloadDownload {
					preloaded = preloadedBytes.Load()
					t.muTorrent.Lock()
					t.PreloadedBytes = preloaded
					t.preloadDownloadBytes = preloaded
					t.muTorrent.Unlock()
				}
				st := torrent.Stats()
				speed := downloadSpeed
				if preloadDownload {
					// The download client writes straight to disk, so the main
					// client's DownloadSpeed stays at zero; derive the speed from
					// the download client's received payload bytes instead.
					cur := st.BytesReadUsefulData.Int64()
					now := time.Now()
					if !haveLast {
						lastBytes = cur
						lastTime = now
						haveLast = true
						speed = 0
					} else {
						elapsed := now.Sub(lastTime).Seconds()
						delta := cur - lastBytes
						if delta < 0 {
							delta = 0
						}
						if elapsed > 0 {
							speed = float64(delta) / elapsed
						} else {
							speed = 0
						}
						lastBytes = cur
						lastTime = now
					}
				}
				statStr := fmt.Sprint(file.Torrent().InfoHash().HexString(), " ",
					utils2.Format(float64(preloaded)), " / ",
					utils2.Format(float64(preloadSize)), " Speed: ",
					utils2.Format(speed), " Peers: ",
					st.ActivePeers, " / ",
					st.TotalPeers, " [ Seeds: ",
					st.ConnectedSeeders, " ]")
				log.TLogln("Preload:", statStr)
				t.AddExpiredTime(timeout)
			case <-stopChan:
				return
			}
		}
	}(logStopChan)

	if ffprobe.Exists() {
		link := settings.LoopbackBaseURL() + "/play/" + torrent.InfoHash().HexString() + "/" + strconv.Itoa(index)
		if data, err := ffprobe.ProbeUrl(link); err == nil {
			t.BitRate = data.Format.BitRate
			t.DurationSeconds = data.Format.DurationSeconds
		}
	}

	// Check if torrent was closed
	t.muTorrent.Lock()
	isClosed := t.Stat == state.TorrentClosed
	t.muTorrent.Unlock()

	if isClosed {
		log.TLogln("End preload: torrent closed")
		return
	}

	// startend -> 8/16 MB
	startend := torrent.Info().PieceLength
	if startend < 8<<20 {
		startend = 8 << 20
	}

	readerStart := file.NewReader()
	if readerStart == nil {
		log.TLogln("End preload: null reader")
		return
	}
	defer readerStart.Close()

	// The download client serves verified pieces from disk; responsive mode
	// would return unverified chunks, so it is only used on the main client.
	if !useDownload {
		readerStart.SetResponsive()
	}
	readerStart.SetReadahead(0)
	readerStartEnd := size - startend

	if readerStartEnd < 0 {
		// Если конец начального ридера оказался за началом
		readerStartEnd = size
	}
	if readerStartEnd > file.Length() {
		// Если конец начального ридера оказался после конца файла
		readerStartEnd = file.Length()
	}

	readerEndStart := file.Length() - startend
	readerEndEnd := file.Length()

	var wg sync.WaitGroup
	var preloadErr error

	// Start end range preload if needed
	if readerEndStart > readerStartEnd {
		wg.Add(1)
		go func() {
			defer wg.Done()

			// Check if we should still preload
			t.muTorrent.Lock()
			shouldPreload := t.Stat == state.TorrentPreload
			t.muTorrent.Unlock()

			if !shouldPreload {
				return
			}

			readerEnd := file.NewReader()
			if readerEnd == nil {
				log.TLogln("Err preload: null reader")
				preloadErr = fmt.Errorf("null reader for end range")
				return
			}
			defer readerEnd.Close() // Ensure reader is always closed

			if !useDownload {
				readerEnd.SetResponsive()
			}
			readerEnd.SetReadahead(0)

			_, err := readerEnd.Seek(readerEndStart, io.SeekStart)
			if err != nil {
				log.TLogln("Err preload seek:", err)
				preloadErr = err
				return
			}

			offset := readerEndStart
			tmp := make([]byte, 32768)
			for offset+int64(len(tmp)) < readerEndEnd {
				n, err := readerEnd.Read(tmp)
				if err != nil {
					if err != io.EOF {
						log.TLogln("Err preload read:", err)
						preloadErr = err
					}
					break
				}
				offset += int64(n)
				preloadedBytes.Add(int64(n))

				// Check if we should continue
				t.muTorrent.Lock()
				shouldContinue := t.Stat == state.TorrentPreload
				t.muTorrent.Unlock()

				if !shouldContinue {
					break
				}
			}
		}()
	}

	// Main preload section
	pieceLength := torrent.Info().PieceLength
	readahead := pieceLength * 4
	if readerStartEnd < readahead {
		readahead = 0
	}
	readerStart.SetReadahead(readahead)

	offset := int64(0)
	tmp := make([]byte, 32768)
	for offset+int64(len(tmp)) < readerStartEnd {
		// Check if we should continue
		t.muTorrent.Lock()
		shouldContinue := t.Stat == state.TorrentPreload
		t.muTorrent.Unlock()

		if !shouldContinue {
			log.TLogln("Preload cancelled")
			break
		}

		n, err := readerStart.Read(tmp)
		if err != nil {
			if err != io.EOF {
				log.TLogln("Error preload:", err)
			}
			break
		}
		offset += int64(n)
		preloadedBytes.Add(int64(n))

		if readahead > 0 && readerStartEnd-(offset+int64(len(tmp))) < readahead {
			readahead = 0
			readerStart.SetReadahead(0)
		}
	}

	// Wait for end range preload to complete
	wg.Wait()

	// Check if end range preload failed
	if preloadErr != nil {
		log.TLogln("End range preload failed:", preloadErr)
	}

	// Final log
	t.muTorrent.Lock()
	finalStat := t.Stat
	t.muTorrent.Unlock()

	if finalStat == state.TorrentPreload {
		st := torrent.Stats()
		log.TLogln("End preload:", file.Torrent().InfoHash().HexString(),
			"Peers:", st.ActivePeers, "/",
			st.TotalPeers, "[ Seeds:",
			st.ConnectedSeeders, "]")
	}
}

func (t *Torrent) findFileIndex(torrent *torrent.Torrent, index int) *torrent.File {
	st := t.Status()
	var stFile *state.TorrentFileStat
	for _, f := range st.FileStats {
		if index == f.Id {
			stFile = f
			break
		}
	}
	if stFile == nil {
		return nil
	}
	for _, file := range torrent.Files() {
		if file.Path() == stFile.Path {
			return file
		}
	}
	return nil
}
