# FileGate

Serve one folder to a chatbot over HTTP.

`filegate` starts a local HTTP API for a folder, opens a Cloudflare quick
tunnel so a chatbot running in the cloud can reach your machine, and prints a
**single URL that already contains the master token**. Give that URL to a
chatbot and it can list, read, edit, create, move, delete and search the files
in the folder.

```
filegate /path/to/folder

  local   http://127.0.0.1:7788/fg_7fKd9xQ2mR4tVb8nYs3wZp6L
  tunnel  https://addressed-rest-rankings-resulted.trycloudflare.com   [online]

  BOT URL  https://addressed-rest-rankings-resulted.trycloudflare.com/fg_7fKd9xQ2mR4tVb8nYs3wZp6L
```

Everything that happens is recorded in an append-only JSONL audit log and shown
live in the terminal dashboard, including changes made by programs other than
the chatbot.

---

## Quick start

```bash
# install the binary (or see "Building from source")
cp filegate ~/.local/bin/     # or anywhere in your PATH

# serve the current folder, with a public tunnel
filegate .

# serve a specific folder on a fixed port, no tunnel (local/LAN bots only)
filegate ~/projects/myapp --port 8080 --no-tunnel
```

Files it keeps in `~/.filegate/` (override with `--state-dir`):

| Path | Purpose |
|---|---|
| `state.json` | the master token for each folder you have served |
| `audit/audit-YYYY-MM-DD.jsonl` | every request and every change, one JSON object per line |
| `bot-prompt.txt` | a paste-ready prompt describing the API, with your live URL in it |
| `bin/cloudflared` | the tunnel binary, downloaded once on first use |

The token is remembered per folder, so restarting gives your chatbot the same
URL. Use `--reset-token` to mint a new one.

---

## What the chatbot sees

The URL it gets is the API base, token included:

```
https://<tunnel-host>/<MASTER-TOKEN>/files/README.md
                                └── everything is under this prefix
```

`GET /<token>/tools` returns a machine-readable guide (with a ready-made
`system_prompt`) and `GET /<token>/openapi.json` returns an OpenAPI 3.0
document pointing at the live URL. Both are handy for importing the API into
ChatGPT Actions, Gemini extensions, or any agent that can read a spec.

---

## API reference

All endpoints are under `/<token>/…`. Auth is also accepted as
`Authorization: Bearer <token>` or `X-Api-Key: <token>`.
Responses are JSON unless the endpoint returns file bytes.

### Reading

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/files/{path}` | Read a file. `?offset=&length=` for a partial read, `?encoding=base64` for binary, `Range:` headers supported. Returns `ETag`, `X-File-Size`, `X-File-Mtime`. |
| `GET` | `/ls/{path}` | List a folder. `?depth=N&glob=*.go` (glob matches at every depth, so `depth=3&glob=*.md` finds every markdown file). |
| `GET` | `/tree/{path}` | Whole nested structure in one call. `?depth=N`. |
| `GET` | `/stat/{path}` | Size, mtime, mode, ETag. |
| `GET` | `/search` | Grep. See below. |
| `GET` | `/audit?n=100` | The last N recorded events. |

Paths may also be passed as `?p=<base64url>` when a path contains characters
that do not survive URL encoding.

### Writing

| Method | Path | Purpose |
|---|---|---|
| `PUT` | `/files/{path}` | Replace a whole file. Atomic, streams, creates parent folders (`?parents=0` to disable). |
| `POST` | `/files/{path}` | `?op=append`, `?op=insert&offset=N`, `?op=overwrite&offset=N&length=M`. Raw body, or a JSON body. |
| `POST` | `/mkdir/{path}` | Create a folder. Idempotent: 201 when created, 200 when it already existed. |
| `POST` | `/mv` | `{"from":"a.txt","to":"dir/b.txt","overwrite":true}`. |
| `DELETE` | `/files/{path}` | Delete a file; `?recursive=1` for a non-empty folder. |

JSON body form for edits:

```json
{"op": "insert", "offset": 42, "data": "new text", "encoding": "text",
 "if_match": "ct-1a2b3c…", "parents": true}
```

`encoding` may be `text` (default) or `base64`, so binary content can be written
from JSON.

### Searching

```
GET /<token>/search?q=TODO&glob=*.go&context=2&max=50
```

| Parameter | Meaning |
|---|---|
| `q` | Text to find, or a pattern when `regex=1` |
| `path` | Restrict the search to a subfolder |
| `glob` | Only files whose name matches, e.g. `*.go` |
| `regex`, `ignore_case` | Matching modes |
| `context` | 0–5 lines of context on each side |
| `max` | Result cap (default 200, hard cap 20000); sets `truncated: true` when hit |
| `max_files`, `max_file_size` | Bounds so a huge tree cannot stall the search |
| `ignore` | Comma-separated path fragments to skip, e.g. `.git,node_modules` |
| `mode=files` | Return matching file paths instead of content matches |

Each match reports `path`, `line`, `column` (1-based byte offset in the line),
`byte_offset` (absolute), the matched `text`, and any `before`/`after` context
lines. Binary files are detected and skipped, and reported in `files_skipped`.

---

## The edit protocol (how the bot avoids clobbering your changes)

1. Read the file, note the `ETag` response header.
2. Send that ETag back on every write as `If-Match: <etag>` (or `?if_match=`,
   or `"if_match"` in a JSON body).
3. If the file changed since the bot read it, the write is refused with
   `412 Precondition Failed` and `X-Current-Etag` tells it the current value.
   Re-read and rebuild the edit.

Writes are also serialized per file, so two concurrent edits can never
interleave, and every replace/insert/overwrite is staged in a temporary file and
renamed into place — a reader never sees a half-written file. `append` is the
one non-atomic operation and rolls itself back if the upload fails.

---

## Status codes

| Code | Meaning |
|---|---|
| 200 / 201 | OK / created |
| 204 / 304 | OPTIONS, or "not modified" for a conditional read |
| 400 | Bad request: bad offset, unknown op, path outside the folder |
| 401 | Missing or wrong token |
| 404 | No such file or folder |
| 409 | Already exists, or folder is not empty |
| 412 | ETag mismatch — re-read and retry |
| 413 | Body larger than `--max-upload` |
| 416 | Offset is past the end of the file |

---

## Reading the live dashboard

The TUI is the default when a terminal is attached. Keys:

| Key | Action |
|---|---|
| `q`, `ctrl+c` | Quit (stops the API and the tunnel) |
| `t` | Turn the Cloudflare tunnel on or off |
| `c` / `u` | Copy the local API URL / the chatbot URL to the clipboard |
| `r` | Reveal or hide the master token |
| `/` | Filter the request log, `Enter` to apply, `Esc` to clear |
| `p` | Pause and resume the live tail |
| `tab` | Switch between the two panes |
| arrows, `PgUp`/`PgDn`, `g`/`G`, `j`/`k` | Scroll |

The left pane is every request the API served (method, path, status, bytes,
latency). The right pane is folder activity: edits made through the API and
changes made by any other program, labelled separately. The API cannot tell you
who made a change, only whether it made it — everything else shows up as
`external`.

`--headless` replaces the UI with the startup banner plus one line per event,
for scripts, systemd units, or piping into another tool.

---

## Safety

The token is the only credential, and it grants **full read, write and delete
access to the folder** to anyone who has the URL. There are no guardrails by
design: the API does exactly what the chatbot asks, including deleting files.

What you get instead:

- A single token, rotated at any time with `--reset-token` (or `r` in the UI).
- An append-only audit log of every request and every change, with timings and
  client addresses, readable from `~/.filegate/audit/` or `GET /<token>/audit`.
- The tunnel can be cut instantly with `t` or `--no-tunnel`, which leaves the
  API reachable only from this machine.
- Paths are always resolved inside the served folder — a request for
  `../../etc/passwd` is contained, not followed.

Anyone with the link can empty the folder. Treat the URL like a password.

---

## Flags

```
filegate [flags] /path/to/folder        # folder defaults to the current directory

  -port int           port for the local API (0 picks a free port)   (default 7788)
  -host string        bind address; 0.0.0.0 exposes it on the LAN    (default 127.0.0.1)
  -token string       master token (default: the saved one, or a new random one)
  -reset-token        mint a fresh token for this folder
  -no-tunnel          local only, no Cloudflare tunnel
  -cloudflared string path to cloudflared, or "auto" to find/download one
  -headless           no TUI, plain log lines
  -quiet              do not print the startup banner
  -state-dir string   where tokens, audit log, prompt and cloudflared live
  -max-upload int     reject bodies larger than this (0 = unlimited)
  -version, --help
```

Flags may appear before or after the folder.

---

## Building from source

```bash
go build -trimpath -o filegate .
go test ./...          # unit and HTTP-level tests
```

The binary is a single static-ish Go executable. `go.mod` pulls
[bubbletea](https://github.com/charmbracelet/bubbletea),
[bubbles](https://github.com/charmbracelet/bubbles),
[lipgloss](https://github.com/charmbracelet/lipgloss) for the dashboard and
[fsnotify](https://github.com/fsnotify/fsnotify) for folder watching.

### Layout

```
main.go                     CLI, wiring, headless and TUI runners
runner.go                   TUI program and headless event loop
internal/filestore          every filesystem operation, path jail, ETags, search
internal/server             HTTP routing, auth, handlers, OpenAPI/tool docs
internal/tunnel             cloudflared discovery, download, lifecycle, URL parsing
internal/audit              JSONL audit log with live subscribers
internal/watch              recursive fsnotify, self-healing rescan, change feed
internal/ui                 Bubble Tea dashboard
```

### Performance notes

Reads are streamed straight from the file descriptor, so a 1 MB read costs
about the same as a 10 KB one; HTTP keep-alive is on; searches scan each file
once with a bounded buffer and stop as soon as the result cap is reached. On
the test fixture, a full 1 MB read is ~12 ms, a 40 000-match grep is ~50 ms, and
an insert into the middle of a file is ~10 ms.

---

## Known limits

- Quick tunnels (`*.trycloudflare.com` URLs) rotate when the app restarts; a
  stable public name needs a Cloudflare account and a named tunnel token.
- The watcher re-checks its watch list every 5 seconds, so a folder that is
  deleted and recreated underneath the app recovers within that window.
- Very large single files (> 16 MB) get a size+mtime ETag instead of a content
  hash, because hashing them would slow every read.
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
- Files upload **sequentially** through a queue with per-file progress bars
  and Cancel buttons.

### 4. Chunked, resumable upload (100 MB chunks by default)
For each file, before sending:
1. `GET /stat/<path>` — if the remote size equals the local size, skip
   (“Already on server”); if it is smaller, **resume** from that offset; if
   larger, restart.
2. First chunk (offset 0): `PUT /files/<path>?parents=1` (raw body).
   Every later chunk: `POST /files/<path>?op=append` (raw body).
   Chunk size is selectable (10 / 50 / **100 MB**).
3. Each chunk retries up to 3 times; after a failure the remote size is
   re-checked so a chunk the server did store is never sent twice.
4. Zero-byte files are a single empty `PUT`. After each file lands, the
   listing and tree refresh.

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
