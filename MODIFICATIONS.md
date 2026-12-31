# Modifications

This repository is a modified fork of [YouROK/TorrServer](https://github.com/YouROK/TorrServer)
(upstream commit `608b05e1`, MatriX.153). It is licensed under the GNU General Public
License v3.0 — see [LICENSE](LICENSE). All original copyright notices and attribution
are retained.

Modifications made on 2026-12-30:

- **Full download to disk.** A single torrent file (for example one episode) or the
  whole torrent can be downloaded completely to `<download-path>/<hash>/<file path>`
  with a `torrent.json` metadata file next to it. The download directory is configured
  with the `--download-path` CLI flag or the `DownloadPath` setting (default
  `<path>/downloads`).
- **Direct-to-disk download storage.** Downloads use a dedicated torrent client with a
  custom storage implementation that writes pieces directly to the destination files.
  The TorrServer RAM cache (`torrstor`) and preload are not used during a download.
  Verified piece completion is persisted so interrupted downloads can be resumed.
- **Playback during download.** When a file is played while its download is active,
  streaming goes through the same download client and its on-disk storage. The reader
  prioritizes pieces around the playback position (readahead), the whole file being
  watched is raised to high priority over other files, already downloaded pieces are
  served from disk, and the full download continues after the player closes.
- **Parallel downloads.** Selecting several files (for example episodes 1 and 10)
  adds them to the active download task; their pieces are downloaded concurrently at
  full speed. Metadata is merged so previously downloaded files stay available.
- **Selective downloads and per-file stop/delete.** Starting a single file downloads
  only that file and clears the selection flag on other files; starting with index 0
  downloads all files. The selected files are
  remembered in `torrent.json` (`selected`), and an inactive download with selected
  but incomplete files reports the `paused` state. A whole download can be paused
  (`pause` action, keeps the selected files) and one file can be paused per-file
  (`pause_file` action, keeps the file selected and reports `paused`), or stopped
  (`stop` action) without canceling the rest of the task, or removed (`remove` with
  an index) which stops it, clears its piece bits, closes every cached file handle
  across all download storage instances for the torrent, deletes it from disk (retrying
  transient Windows file locks in the background) and drops it
  from the metadata; removing the last file deletes the download directory.
  A boundary piece shared with a surviving neighbour file is not cleared on removal,
  and an already cleared boundary bit is healed when the neighbour is complete on disk.
  The same heal applies while downloading: a boundary piece crossing into an untracked
  neighbour cannot be verified and is restored when the file is otherwise complete.
  Live status uses the storage bitmap, the torrent cache is resynchronised when a piece
  is cleared or healed, and progress is capped below 100% until every piece is verified.
  Files currently being watched or read report `in_use` in the download status, and
  the UI asks for confirmation before deleting such a file.
  A boundary piece shared with a file that becomes newly tracked is cleared so the
  previously skipped slice of the new file is fetched; all storage impls for one hash
  share a single piece bitmap, and the task flushes and re-checks the disk bitmap
  before reporting `done`. Boundary pieces marked complete are verified against the
  torrent SHA1 when a file becomes a target; a mismatch clears the bit so the piece is
  refetched. Healing skips tracked neighbours only when they still cover their slice,
  and `getFile` does not poison an untracked file as deleted.
- **Shared piece bitmap and reliable completion.** Every open direct-to-disk
  storage for one torrent shares a single piece bitmap, so a closing stream
  storage can no longer flush an older bitmap over `pieces.bin` and lose
  pieces verified by the download task. When a file becomes tracked after its
  neighbour was already downloaded, the boundary piece they share is cleared
  and fetched again so the new file's bytes are actually written (the
  neighbour's earlier download skipped the then-untracked file, leaving zeros).
  The done state is reported only after the live bitmap is flushed and each
  target file is re-checked against `pieces.bin` on disk.
- **Download progress log.** The server logs progress once per second in its own
  format: `Download: <hash> <downloaded> / <total> (<percent>%) Speed: ... Peers: ... [ Seeds: ... ]`.
- **Serving downloaded files.** `/play/:hash/:id` and `/stream?...&play` serve a fully
  downloaded file from disk with HTTP Range support, including after the torrent is
  dropped or the server is restarted and without any peers.
- **Download API.** `POST /downloads` (`start`, `cancel`, `remove`), `GET /downloads`,
  `GET /downloads/:hash`, and the `download` action on `POST /torrents`.
- **Web UI.** Per-file and whole-torrent download buttons in the torrent details
  (All files and Playlist tabs), download progress, cancel button, and a
  `DownloadPath` field in Settings. Translations added for all bundled locales.
- **Stream survives download task end.** A finished, canceled, or failed download task
  no longer drops its torrent while a stream is still reading from it: the torrent is
  dropped only when the last active stream releases it, so the HTTP response is not cut
  off mid-file. Removing a download still force-drops the torrent so its files can be
  deleted.
- **No responsive mode in streaming.** Streaming no longer enables the torrent reader's
  responsive mode, which returned chunks before the piece SHA1 was verified; a corrupt
  piece from a bad peer could reach the player as a decode error. Streaming now waits
  for verified pieces. The `ResponsiveMode` setting remains for other paths.
- **Download speed from received bytes.** Download speed is computed from the
  torrent's cumulative `BytesReadUsefulData` counter (payload bytes as chunks
  arrive) instead of completed pieces, so the UI and log no longer show 0 between
  piece completions.
- **Preload through the download client.** Preload for files managed by the download
  system goes through the download client and `downloadStorage` instead of the main
  client's RAM cache. Already verified pieces from `pieces.bin` are read from disk and
  are not fetched again from the swarm. The piece bitmap is validated against the file
  sizes on disk when the storage opens, and `ReadAt` clears a piece's completion bit
  when its file is missing or truncated, so missing or damaged pieces are never treated
  as ready.
- **Tests.** Unit tests for download path sanitization, download status, Range serving
  from disk, and the direct-to-disk storage.
