# AGENTS.md — TorrServer fork (D:\OpenCode\Torrserve)

Modified fork of YouROK/TorrServer (MatriX.153, GPL-3.0). Fork changes are listed in
`MODIFICATIONS.md`; the download system (`server/torr/download*.go`) is fork-only
code — read `MODIFICATIONS.md` before touching it.

## Toolchain and build

- Go binary is vendored: `toolchains\go\bin\go.exe` (Go 1.27.x local; `server/go.mod`
  declares 1.25.7). Always run with `GOTOOLCHAIN=local CGO_ENABLED=0`.
- Build the shipped Windows exe from `server\`:
  `..\toolchains\go\bin\go.exe build -tags=nosqlite -trimpath -ldflags='-s -w' -o ..\dist\TorrServer-windows-amd64.exe ./cmd`
- The exe serves the **embedded** web UI. `web/src` edits only reach the exe after:
  1. `cd web; npm test -- --watchAll=false` (react-scripts; 70+ jest tests)
  2. `npm run build` → new hashed `web/build/static/js/main.<hash>.js`
  3. copy `web/build/*` into `server/web/pages/template/pages/` and delete the old
     `main.<oldhash>.*` files
  4. update `//go:embed` names + ETags in `server/web/pages/template/html.go` and
     `server/web/pages/template/route.go` (`md5sum` of each asset, lowercase). The
     index.html/asset-manifest.json in the copied build already reference the new hash.
  `gen_web.go` exists but the manual copy above is what was verified.
- `dist/` is the user's runtime data (`config.db`, `settings.json`, `downloads/`,
  `debug.log`, exe). Treat as user data: do not delete, do not accidentally run a
  stale process against it when testing. Running servers hold old binaries and mem
  state; after rebuilding the user restarts the exe (do not leave a server running
  unless asked for diagnosis).
- Server CLI flags (see `server/cmd/main.go`): `-p <port>`, `-d <data dir>`. For
  isolated verification copy `settings.json`/`config.db`/`downloads` metadata to a temp
  dir and run on another port (`-p 8093 -d <temp>`); never mutate `dist/downloads`.

## Tests and known failures

- From `server\`: `go test ./torr/... -skip "TestStreamBufferMultipartAndHead" -count=1`
  — `TestStreamBufferMultipartAndHead` is a pre-existing failure (Go version vs
  `go.mod`), ignore it. Web API / template tests: `go test ./web/api/... ./web/pages/template/...`.
- Download tests use temp dirs via `setupDownloadTestDir(t)`; no network needed.
- UI tests mock `axios` and `react-i18next`; e.g.
  `web/src/components/DialogTorrentDetailsContent/Table/index.test.jsx` covers
  select/cancel/per-file actions, pause, and the in-use delete confirmation.

## Download system invariants (server/torr/download*.go)

- Download-to-disk uses a **dedicated torrent client** (`getDownloadClient`,
  `downloadStorage`) writing pieces straight to `<download-path>/<hash>/<path>`;
  `torrserver` RAM cache/`torrstor` is not used for downloads. Completeness is
  the verified piece bitmap `pieces.bin`, not file size.
- `torrent.json` (next to files) stores `DownloadFileMeta` (id/path/length, `selected`,
  `paused`) plus `info_bytes`/`trackers`; `selected=false` incomplete files show as
  stopped, `selected=true` incomplete inactive files show `paused`.
- `StartDownload(hash, index)`: index > 0 selects ONLY that file (clears `selected` on
  others via `applyDownloadSelection`); index 0 selects all. An active task adds
  targets in parallel (`addTarget` keeps old targets).
- Per-file stop/pause/remove and whole pause live in `download.go`; API actions in
  `server/web/api/downloads.go` (`start`, `stop`, `pause`, `pause_file`, `cancel`,
  `remove`, `list`).
- Piece bitmap is shared across files: boundary pieces span neighbours. Removing a
  file must not clear a boundary piece that a surviving neighbour on disk relies on;
  missing boundary bits are healed when the other file is complete (`heal*`,
  `repairSharedBoundaryPieces`). While downloading, a boundary piece crossing into an
  untracked (not in `torrent.json`) file can never verify — it is healed the same way.
- Live status uses the storage bitmap (`downloadedFileStateLive`), resynchronises the
  torrent's cached piece state (`syncTargetFilePieces`), and progress is capped below
  100% while `complete=false`.
- File handle lifecycle: `downloadStorages` keeps ALL live impls per hash; removal
  closes every cached `*os.File` handle before `os.Remove` (Windows sharing
  violations). Retries are bounded/backgrounded (`removeDownloadFileWithRetry`,
  `scheduleDownloadRemoveRetry`) and keep retrying handle release.
- Streaming/preload of managed files goes through the download client
  (`acquireDownloadTorrentForFile`, `ServeDownloadedFile`); no `SetResponsive()`.
  Active streams pin the torrent so a finished task never drops it mid-response.
- `watchedFiles` ref-counts active readers of a file; `DownloadFileStatus.InUse`
  (`in_use`) is exposed so the UI asks confirmation before deleting a file in use.
- `pieces.bin` must be flushed periodically (task tick `flushDownloadStorage`) —
  `MarkComplete` only flushes every 5s; a task that stays alive would otherwise keep
  the last pieces only in memory.

## Web UI conventions

- Material-UI v4 (`@material-ui/core`/`icons`), i18n keys added to ALL 7 locales in
  `web/src/locales/{bg,en,fr,ro,ru,ua,zh}/translation.json` (ru is the reference).
- Download status polling lives in
  `web/src/components/DialogTorrentDetailsContent/useDownloadStatus.js` (GET every
  1.5s); actions are POSTs to `downloadsHost()`. "All files" tree and "Playlist" table
  are separate components that duplicate the action buttons — keep both in sync (the
  table also renders a mobile short-table).
- New UI action = `useDownloadStatus` callback + button in AllFiles & Table (+
  TorrentFunctions for whole-download actions) + locale keys + jest test.
- No emoji in code/comments; comments explain WHY.

## Verification habits

- After changing Go download code: run the targeted tests above, rebuild the exe
  (`dist\TorrServer-windows-amd64.exe`), leave the server stopped, and check the live
  data (`dist/downloads/<hash>/torrent.json`, `pieces.bin`) with read-only scripts
  rather than trusting cached status.
- Do not loop on the same read command without a state change; one state snapshot
  per phase.
