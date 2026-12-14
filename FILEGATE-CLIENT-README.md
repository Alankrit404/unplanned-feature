# FileGate Client — website plan & implementation

A small static website (no build step, no dependencies) that talks directly to a
FileGate server. The user enters the **server URL** and **token**, browses **all
files on the remote side**, and **sends files or whole folders** by drag & drop
or by choosing them.

## Plan

### 1. Connect (URL + token)
- Inputs: Server URL (e.g. `https://…trycloudflare.com`), Token (`fg_…`, masked
  with a “show token” toggle).
- Pasting the full base URL (`…/<token>`) also works — the token segment is
  stripped automatically.
- “Remember on this device” stores URL+token in `localStorage` only; otherwise
  nothing is persisted. The token is masked in every error message.
- Validation: `GET /<token>/info`.

### 2. View all remote files
- **Folder view:** `GET /<token>/ls/<path>` — breadcrumbs, folders first,
  name/size/modified, per-folder name filter. Folder sizes are recursive
  totals (see below), not the server's directory-entry size.
- **Tree view:** `GET /<token>/tree?depth=6` — every file recursively;
  click a folder to open it, a file to download.
- Actions: **Open**, **Download** (`GET /files/<path>`), **⤓ .zip** (below), **Rename**
  (`POST /mv`), **Delete** (`DELETE /files/<path>?recursive=1` for folders),
  **＋ New folder** (`POST /mkdir/<path>?parents=1`), **Refresh**.

### 2b. Download a folder as .zip
- Available per folder in the list and in the tree ( **⤓ .zip** ), and for the
  folder currently being browsed (toolbar **⤓ Folder (.zip)**; at the root it
  downloads everything as `files.zip`).
- The archiver module **JSZip 3.10.1** is vendored at `vendor/jszip.min.js`
  (loaded before `app.js`, with a CDN fallback if that copy fails to load).
- Flow: list the folder recursively (`/ls`), fetch each file
  (`GET /files/<path>`), add it to the JSZip archive under
  `<folder-name>/…` preserving structure, then
  `generateAsync({type:"blob", compression:"STORE"})` and trigger a browser
  download of `<folder-name>.zip`. Progress and **Cancel** are shown while
  zipping. `STORE` is used so already-compressed media isn't recompressed.
- Limitation: the zip is built in browser memory, so very large folders
  (the UI warns above 200 MB) may be slow or run out of memory.

### 2c. Folder sizes
- Every folder row shows its **recursive total size** in the Size column, the
  tree view shows it next to each folder name, and the folder you're browsing
  shows `total size: … (N files, recursive)` under the breadcrumbs.
- Sizes come first (instantly, approximately) from the already-loaded
  `/tree` response, then are refined to exact values by walking the current
  subtree with `/ls` (metadata only — file contents are never fetched).
  Cached sizes are invalidated on refresh/upload/delete/rename.

### 3. Send files & folders
- **Choose files…** — `<input type=file multiple>`.
- **Choose folder…** — `<input type=file webkitdirectory multiple>`; relative
  paths (`webkitRelativePath`) are preserved on the server.
- **Drag & drop** — anywhere on the page (overlay) or onto the dropzone.
  `webkitGetAsEntry()` walks dropped folders recursively (handling the
  100-entries-per-batch `readEntries` limit) and keeps their structure.
- Destination = the folder currently being browsed (shown in the UI).
- Files upload through a queue with per-file progress bars and Cancel buttons.
- **Parallel transfers (⚙ Parallel button, top of page):** click it to set how
  many files upload and download in parallel (1–10, default ×3, remembered in
  `localStorage`). Uploads run as a worker pool of that size (raising the
  limit mid-queue spawns more workers immediately); folder-zip downloads
  fetch files with the same concurrency.

### 4. Chunked, resumable upload (100 MB chunks by default)
For each file, before sending:
1. `GET /stat/<path>` — if the remote size equals the local size, skip
   (“Already on server”); if it is smaller, **resume** from that offset; if
   larger, restart.
2. First chunk (offset 0): `PUT /files/<path>?parents=1` (raw body).
   Every later chunk: `POST /files/<path>?op=append` (raw body).
   Chunk size is selectable (10 / 50 / **100 MB**). When Parallel is above
   ×1, chunks are capped at 8 MB (`effectiveChunkSize`) so parallel files
   interleave on the server/uplink instead of one 100 MB chunk hiding the
   others at 0% — this was mistaken for one-by-one uploading.
3. Each chunk retries up to 3 times; after a failure the remote size is
   re-checked so a chunk the server did store is never sent twice.
4. Zero-byte files are a single empty `PUT`. When the upload queue drains,
   the listing and tree refresh.

### 5. Layout
- Header with connection status pill.
- Card 1: connect form. Card 2 (left): remote files, table + tree.
  Card 3 (right): dropzone, chunk-size select, upload queue.
- Responsive: the two columns stack on narrow screens.
  Plain CSS, system fonts, ARIA labels / live-region status.

### Possible next steps (not in v1)
- Download a whole folder (walk the tree, zip client-side).
- Persisted resume across page reloads (store target+size per file).
- Multi-server switcher; QR-code paste for the token.

## Run it

Any static server works, e.g.:

```bash
cd /home/ayush/Desktop/Hi
python3 -m http.server 8000
# open http://localhost:8000
```

Then enter the FileGate URL + token, click **Connect**, browse the remote
files, and drag & drop (or choose) files/folders to send them.
The FileGate API sends `Access-Control-Allow-Origin: *`, so the browser can
call it directly from `localhost`.

## Files

| File         | Purpose                              |
|--------------|--------------------------------------|
| `index.html` | Page structure (connect / browse / send) |
| `styles.css` | Dark theme, cards, dropzone, queue   |
| `app.js`     | FileGate API client, browsing, chunked uploads, folder-zip download |
| `vendor/jszip.min.js` | JSZip 3.10.1 archiver module (MIT/GPLv3) used to zip folders client-side |
| `README.md`  | This plan                            |
