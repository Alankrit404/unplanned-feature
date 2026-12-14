/* FileGate Client — browse a remote FileGate folder and upload files/folders.
 *
 * FileGate API used (base = <server-url>/<token>):
 *   GET    /info                    validate connection
 *   GET    /ls/{path}               list one folder
 *   GET    /tree?depth=N            recursive listing (all files)
 *   GET    /stat/{path}             size/etag (used to resume uploads)
 *   GET    /files/{path}            download
 *   PUT    /files/{path}?parents=1  first chunk of an upload (raw body)
 *   POST   /files/{path}?op=append  later chunks (raw body)
 *   POST   /mkdir/{path}            create folder
 *   POST   /mv                      rename/move  {from,to,overwrite}
 *   DELETE /files/{path}?recursive=1
 */
"use strict";

/* ---------- pure helpers (also unit-testable under Node) ---------- */

function normalizeConnection(rawUrl, rawToken) {
  let url = String(rawUrl || "").trim().replace(/\/+$/, "");
  const token = String(rawToken || "").trim().replace(/^\/+/, "");
  if (!url) throw new Error("Enter the server URL.");
  if (!token) throw new Error("Enter the token.");
  if (!/^[a-z][a-z0-9+.-]*:/i.test(url)) url = "https://" + url;

  let parsed;
  try { parsed = new URL(url); } catch (e) { throw new Error("That URL does not look valid."); }

  // If the user pasted the full base URL (…/<token>), strip the token segment.
  let pathname = parsed.pathname.replace(/\/+$/, "");
  const segments = pathname.split("/").filter(Boolean);
  if (segments.length && segments[segments.length - 1] === token) {
    segments.pop();
    pathname = "/" + segments.join("/");
  }
  const server = parsed.origin + (pathname === "/" ? "" : pathname);
  return { server, token, base: server + "/" + encodeURIComponent(token) };
}

function encodePath(path) {
  if (!path) return "";
  return String(path).split("/").filter(function (s) { return s !== ""; })
    .map(encodeURIComponent).join("/");
}

function joinRemote(folder, rel) {
  const f = String(folder || "").replace(/^\/+|\/+$/g, "");
  const r = String(rel || "").replace(/^\/+/, "");
  return f ? f + "/" + r : r;
}

function basenameRemote(path) {
  const parts = String(path || "").split("/").filter(Boolean);
  return parts.length ? parts[parts.length - 1] : "";
}

function sanitizeFileLabel(label) {
  const clean = String(label || "files").replace(/[\\/:*?"<>|]+/g, "_").trim();
  return clean || "files";
}

/* Recursively sum file sizes in a /tree node. Fills sizes[path]/counts[path]
 * for every folder and returns {size, count} for the node itself. */
function indexTreeFolderSizes(node, sizes, counts) {
  if (!node) return { size: 0, count: 0 };
  if (node.type !== "dir") {
    return { size: Number(node.size) || 0, count: 1 };
  }
  let total = 0, count = 0;
  const kids = node.children || [];
  for (const child of kids) {
    const sub = indexTreeFolderSizes(child, sizes, counts);
    total += sub.size; count += sub.count;
  }
  if (typeof node.path === "string") { sizes[node.path] = total; counts[node.path] = count; }
  return { size: total, count: count };
}

function normalizeParallel(value) {
  const n = parseInt(value, 10);
  if (!Number.isFinite(n)) return 3;
  return Math.max(1, Math.min(10, n));
}

function formatSize(bytes) {
  const n = Number(bytes) || 0;
  if (n < 1024) return n + " B";
  const units = ["KB", "MB", "GB", "TB"];
  let v = n, u = "B";
  for (const unit of units) { v = v / 1024; u = unit; if (v < 1024) break; }
  return v.toFixed(v >= 100 ? 0 : 1) + " " + u;
}

function escapeHtml(s) {
  return String(s).replace(/[&<>"']/g, function (c) {
    return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c];
  });
}

/* ---------- browser app ---------- */

function initApp() {
  const $ = function (id) { return document.getElementById(id); };
  const els = {
    url: $("urlInput"), token: $("tokenInput"), showToken: $("showToken"),
    remember: $("remember"), connectForm: $("connectForm"), connectBtn: $("connectBtn"),
    disconnectBtn: $("disconnectBtn"), connStatus: $("connStatus"), pill: $("connPill"),
    refreshBtn: $("refreshBtn"), newFolderBtn: $("newFolderBtn"), breadcrumbs: $("breadcrumbs"),
    downloadCurrentBtn: $("downloadCurrentBtn"), folderTotal: $("folderTotal"), parallelBtn: $("parallelBtn"),
    zipBox: $("zipBox"), zipProgress: $("zipProgress"), zipStatus: $("zipStatus"), zipCancelBtn: $("zipCancelBtn"),
    filter: $("filterInput"), fileRows: $("fileRows"), tree: $("tree"), treeBox: $("treeBox"),
    destLabel: $("destLabel"), dropzone: $("dropzone"),
    chooseFilesBtn: $("chooseFilesBtn"), chooseFolderBtn: $("chooseFolderBtn"),
    fileInput: $("fileInput"), folderInput: $("folderInput"),
    chunkSelect: $("chunkSelect"), queue: $("queue"), clearDoneBtn: $("clearDoneBtn"),
  };

  const state = {
    base: null, server: null, token: null, connected: false,
    currentPath: "", currentEntries: [], treeRoot: null,
    queue: [], uploading: false, nextId: 1,
    zipping: false, zipController: null, parallelLimit: 3, activeWorkers: 0,
    folderSizes: Object.create(null), folderFileCounts: Object.create(null), folderSizeExact: Object.create(null),
    measuringPath: null, folderSizesPromise: null,
  };

  try { state.parallelLimit = normalizeParallel(localStorage.getItem("filegate.parallel")); } catch (e) { state.parallelLimit = 3; }
  function parallelLimit() { return normalizeParallel(state.parallelLimit); }
  function updateParallelBtn() {
    if (els.parallelBtn) els.parallelBtn.textContent = "⚙ Parallel ×" + parallelLimit();
  }

  function sanitize(text) {
    let t = String(text || "");
    if (state.token) t = t.split(state.token).join("***");
    return t;
  }
  function setStatus(msg, kind) {
    els.connStatus.textContent = msg || "";
    els.connStatus.className = "status" + (kind ? " " + kind : "");
  }
  function setConnected(on) {
    state.connected = on;
    els.pill.textContent = on ? "Connected" : "Not connected";
    els.pill.className = "pill " + (on ? "pill-on" : "pill-off");
    els.disconnectBtn.disabled = !on;
    els.refreshBtn.disabled = !on;
    els.downloadCurrentBtn.disabled = !on || state.zipping;
    els.newFolderBtn.disabled = !on;
    updateFolderTotalDisplay();
    els.destLabel.textContent = on ? ("/" + state.currentPath + (state.currentPath ? "/" : "")) : "— (connect first)";
  }
  /* ----- folder sizes (recursive totals, shown in the Size column) ----- */

  function updateFolderTotalDisplay() {
    if (!els.folderTotal) return;
    if (!state.connected) { els.folderTotal.textContent = ""; return; }
    const p = state.currentPath;
    const label = p ? "/" + p : "/ (server root)";
    if (p in state.folderSizes) {
      const n = state.folderFileCounts[p];
      els.folderTotal.textContent = "📁 " + label + " — total size: " + formatSize(state.folderSizes[p]) +
        (typeof n === "number" ? " (" + n + " file" + (n === 1 ? "" : "s") + ", recursive)" : " (recursive)");
    } else {
      els.folderTotal.textContent = "📁 " + label + " — calculating total folder size…";
    }
  }

  function invalidateFolderSizes(underPath) {
    const prefixes = [""];
    if (underPath) {
      const parts = underPath.split("/").filter(Boolean);
      let acc = "";
      for (const part of parts) { acc = acc ? acc + "/" + part : part; prefixes.push(acc); }
    }
    for (const key of Object.keys(state.folderSizes)) {
      if (!underPath || key === underPath || key.startsWith(underPath + "/") || prefixes.includes(key)) {
        delete state.folderSizes[key];
        delete state.folderFileCounts[key];
        delete state.folderSizeExact[key];
      }
    }
  }

  function refreshFolderSizes(rootPath) {
    if (!state.connected) return;
    const root = rootPath || "";
    updateFolderTotalDisplay();
    if (state.folderSizeExact[root]) return;
    if (state.folderSizesPromise && state.measuringPath === root) return state.folderSizesPromise;
    const baseSnap = state.base;
    state.measuringPath = root;
    const measureDir = async function (dir) {
      const data = await api(dir ? "/ls/" + encodePath(dir) : "/ls");
      let total = 0, count = 0;
      for (const entry of (data.entries || [])) {
        if (entry.type === "dir") {
          const sub = await measureDir(entry.path);
          total += sub.size; count += sub.count;
        } else {
          total += Number(entry.size) || 0; count += 1;
        }
      }
      state.folderSizes[dir] = total;
      state.folderFileCounts[dir] = count;
      state.folderSizeExact[dir] = true;
      return { size: total, count: count };
    };
    state.folderSizesPromise = (async function () {
      try { await measureDir(root); }
      catch (e) { /* keep any tree-derived estimate */ }
      finally {
        if (state.measuringPath === root) { state.measuringPath = null; state.folderSizesPromise = null; }
      }
      if (state.connected && state.base === baseSnap) {
        renderRows();
        if (state.treeRoot) renderTree();
        updateFolderTotalDisplay();
      }
    })();
    return state.folderSizesPromise;
  }

  function chunkSize() { return parseInt(els.chunkSelect.value, 10) || 104857600; }
  // With 100 MB chunks and several files in parallel, one file's chunk can
  // occupy the server/uplink for ~25s while the others sit at 0%, which looks
  // exactly like one-by-one uploading. Cap chunks at 8 MB when parallelism
  // is on so the files interleave and every progress bar keeps moving.
  function effectiveChunkSize() {
    const selected = chunkSize();
    return parallelLimit() > 1 ? Math.min(selected, 8 * 1024 * 1024) : selected;
  }

  async function readBody(res) {
    const text = await res.text();
    try { return { text: text, json: text ? JSON.parse(text) : null }; }
    catch (e) { return { text: text, json: null }; }
  }
  async function api(path, options) {
    const res = await fetch(state.base + path, options || {});
    const body = await readBody(res);
    if (!res.ok) {
      const msg = (body.json && body.json.error) || body.text || ("HTTP " + res.status);
      throw new Error(sanitize(msg) + " (HTTP " + res.status + ")");
    }
    return body.json !== null ? body.json : body.text;
  }

  /* ----- connection ----- */

  async function connect() {
    let conn;
    try { conn = normalizeConnection(els.url.value, els.token.value); }
    catch (e) { setStatus(e.message, "err"); return false; }

    state.server = conn.server; state.token = conn.token; state.base = conn.base;
    setStatus("Connecting…");
    try {
      await api("/info");
    } catch (e) {
      state.base = null; state.token = null; setConnected(false);
      setStatus("Connection failed: " + e.message, "err");
      return false;
    }

    if (els.remember.checked) {
      try {
        localStorage.setItem("filegate.url", els.url.value.trim());
        localStorage.setItem("filegate.token", els.token.value.trim());
      } catch (e) { /* private mode — ignore */ }
    } else {
      try { localStorage.removeItem("filegate.token"); localStorage.removeItem("filegate.url"); } catch (e) {}
    }

    state.currentPath = "";
    setConnected(true);
    setStatus("Connected to " + sanitize(conn.server), "ok");
    await loadList("");
    await loadTree();
    return true;
  }

  function disconnect() {
    state.base = null; state.token = null; state.server = null;
    state.currentPath = ""; state.currentEntries = []; state.treeRoot = null;
    state.folderSizes = Object.create(null); state.folderFileCounts = Object.create(null); state.folderSizeExact = Object.create(null);
    setConnected(false);
    setStatus("Disconnected.");
    renderBreadcrumbs();
    els.fileRows.innerHTML = '<tr><td colspan="4" class="muted">Connect first — the remote files will appear here.</td></tr>';
    els.tree.textContent = "Not loaded yet.";
  }

  els.connectForm.addEventListener("submit", function (ev) { ev.preventDefault(); connect(); });
  els.disconnectBtn.addEventListener("click", disconnect);
  els.showToken.addEventListener("change", function () {
    els.token.type = els.showToken.checked ? "text" : "password";
  });
  if (els.parallelBtn) {
    els.parallelBtn.addEventListener("click", function () {
      const answer = prompt("How many files should upload and download in parallel? (1-10)", String(parallelLimit()));
      if (answer == null) return;
      if (!/^\d+$/.test(answer.trim())) { setStatus("Enter a whole number between 1 and 10.", "err"); return; }
      state.parallelLimit = normalizeParallel(answer);
      try { localStorage.setItem("filegate.parallel", String(state.parallelLimit)); } catch (e) { /* ignore */ }
      updateParallelBtn();
      setStatus("Parallel uploads/downloads set to ×" + parallelLimit() + ".", "ok");
      scheduleUploads();
    });
    updateParallelBtn();
  }

  /* ----- browsing ----- */

  function renderBreadcrumbs() {
    const parts = state.currentPath ? state.currentPath.split("/") : [];
    let html = '<button type="button" data-nav="">⌂ Root</button>';
    let acc = "";
    parts.forEach(function (p, i) {
      acc = acc ? acc + "/" + p : p;
      const last = i === parts.length - 1;
      html += '<span aria-hidden="true">/</span>' +
        (last ? '<span class="current">' + escapeHtml(p) + "</span>"
              : '<button type="button" data-nav="' + escapeHtml(acc) + '">' + escapeHtml(p) + "</button>");
    });
    els.breadcrumbs.innerHTML = html;
    updateFolderTotalDisplay();
    els.destLabel.textContent = state.connected
      ? ("/" + state.currentPath + (state.currentPath ? "/" : "")) : "— (connect first)";
  }

  els.breadcrumbs.addEventListener("click", function (ev) {
    const btn = ev.target.closest("[data-nav]");
    if (btn) loadList(btn.getAttribute("data-nav"));
  });

  function renderRows() {
    const q = els.filter.value.trim().toLowerCase();
    const rows = state.currentEntries.filter(function (e) {
      return !q || e.name.toLowerCase().includes(q);
    });
    if (!state.connected) return;
    if (!rows.length) {
      els.fileRows.innerHTML = '<tr><td colspan="4" class="muted">' +
        (q ? "No entries match the filter." : "This folder is empty.") + "</td></tr>";
      return;
    }
    // Folders first, then files, alphabetical.
    rows.sort(function (a, b) {
      if (a.type !== b.type) return a.type === "dir" ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
    els.fileRows.innerHTML = rows.map(function (e) {
      const isDir = e.type === "dir";
      const when = e.mtime ? new Date(e.mtime).toLocaleString() : "—";
      const nameHtml = isDir
        ? '<button type="button" class="name-btn" data-action="open" data-path="' + escapeHtml(e.path) + '">📁 ' + escapeHtml(e.name) + "</button>"
        : "<span>📄 " + escapeHtml(e.name) + "</span>";
      const actions =
        (isDir ? '<button type="button" class="icon-btn" data-action="open" data-path="' + escapeHtml(e.path) + '">Open</button>' +
                 '<button type="button" class="icon-btn" data-action="download-zip" data-path="' + escapeHtml(e.path) + '"' + (state.zipping ? " disabled" : "") + '>⤓ .zip</button>'
               : '<button type="button" class="icon-btn" data-action="download" data-path="' + escapeHtml(e.path) + '">Download</button>') +
        '<button type="button" class="icon-btn" data-action="rename" data-path="' + escapeHtml(e.path) + '">Rename</button>' +
        '<button type="button" class="icon-btn danger" data-action="delete" data-path="' + escapeHtml(e.path) + '" data-type="' + escapeHtml(e.type) + '">Delete</button>';
      const sizeHtml = isDir
        ? ((e.path in state.folderSizes) ? formatSize(state.folderSizes[e.path]) : '<span class="muted" title="Calculating folder size…">…</span>')
        : formatSize(e.size);
      return "<tr><td>" + nameHtml + "</td><td>" + sizeHtml +
        "</td><td>" + escapeHtml(when) + '</td><td class="actions-col">' + actions + "</td></tr>";
    }).join("");
  }

  async function loadList(path) {
    if (!state.connected) return;
    state.currentPath = path || "";
    renderBreadcrumbs();
    try {
      const data = await api(path ? "/ls/" + encodePath(path) : "/ls");
      state.currentEntries = (data && data.entries) || [];
      renderRows();
      refreshFolderSizes(state.currentPath);   // fills in folder sizes in the background
    } catch (e) {
      setStatus("Could not list folder: " + e.message, "err");
      state.currentEntries = [];
      renderRows();
    }
  }

  function renderTreeNode(node) {
    const isDir = node.type === "dir";
    const dirSize = isDir
      ? ((node.path in state.folderSizes) ? formatSize(state.folderSizes[node.path]) : "…")
      : null;
    const label = (isDir ? "📁 " : "📄 ") + escapeHtml(node.name) +
      (isDir ? ' <span class="sz">(' + dirSize + ")</span>" : ' <span class="sz">(' + formatSize(node.size) + ")</span>");
    const btn = '<button type="button" data-tree-path="' + escapeHtml(node.path || "") +
      '" data-tree-type="' + escapeHtml(node.type) + '">' + label + "</button>" +
      (isDir ? ' <button type="button" class="icon-btn" data-tree-zip="' + escapeHtml(node.path || "") +
               '" title="Download this folder as .zip" aria-label="Download folder as zip"' +
               (state.zipping ? " disabled" : "") + ">⤓ .zip</button>" : "");
    let html = "<li>" + btn;
    if (isDir && node.children && node.children.length) {
      html += "<ul>" + node.children.map(renderTreeNode).join("") + "</ul>";
    }
    return html + "</li>";
  }

  function renderTree() {
    if (!state.treeRoot) return;
    const kids = state.treeRoot.children || [];
    els.tree.innerHTML = kids.length
      ? "<ul>" + kids.map(renderTreeNode).join("") + "</ul>"
      : '<span class="muted">The server folder is empty.</span>';
    els.tree.className = "tree";
  }

  async function loadTree() {
    if (!state.connected) return;
    try {
      const data = await api("/tree?depth=6");
      state.treeRoot = data;
      // Instant (tree-derived) folder sizes; exact /ls measurement refines them.
      const sizes = Object.create(null), counts = Object.create(null);
      indexTreeFolderSizes(data, sizes, counts);
      for (const p of Object.keys(sizes)) {
        if (!state.folderSizeExact[p]) {
          state.folderSizes[p] = sizes[p];
          state.folderFileCounts[p] = counts[p];
        }
      }
      renderTree();
      renderRows();
      updateFolderTotalDisplay();
    } catch (e) {
      els.tree.textContent = "Could not load tree: " + e.message;
    }
  }

  els.tree.addEventListener("click", function (ev) {
    const zipBtn = ev.target.closest("[data-tree-zip]");
    if (zipBtn) { downloadFolderZip(zipBtn.getAttribute("data-tree-zip")); return; }
    const btn = ev.target.closest("[data-tree-path]");
    if (!btn) return;
    const p = btn.getAttribute("data-tree-path");
    if (btn.getAttribute("data-tree-type") === "dir") loadList(p);
    else download(p);
  });

  async function refresh() {
    invalidateFolderSizes(state.currentPath);
    await loadList(state.currentPath);
    await loadTree();
  }
  els.refreshBtn.addEventListener("click", refresh);
  els.filter.addEventListener("input", renderRows);

  function download(path) {
    if (!state.connected) return;
    const a = document.createElement("a");
    a.href = state.base + "/files/" + encodePath(path);
    a.download = path.split("/").pop();
    a.target = "_blank"; a.rel = "noopener";
    document.body.appendChild(a); a.click(); a.remove();
  }

  /* ----- download a whole folder as a .zip (JSZip archiver module) ----- */

  async function ensureJSZip() {
    if (typeof window !== "undefined" && window.JSZip) return window.JSZip;
    // Fallback: load the same archiver module from CDN if the vendored copy failed.
    await new Promise(function (resolve, reject) {
      const s = document.createElement("script");
      s.src = "https://cdnjs.cloudflare.com/ajax/libs/jszip/3.10.1/jszip.min.js";
      s.onload = resolve;
      s.onerror = function () { reject(new Error("Could not load the JSZip archiver module.")); };
      document.head.appendChild(s);
    });
    if (typeof window !== "undefined" && window.JSZip) return window.JSZip;
    throw new Error("JSZip archiver module is not available.");
  }

  async function collectFolderFiles(rootPath) {
    const out = [];
    async function walk(dir, relBase) {
      const data = await api(dir ? "/ls/" + encodePath(dir) : "/ls");
      const entries = ((data && data.entries) || []).slice().sort(function (a, b) {
        if (a.type !== b.type) return a.type === "dir" ? -1 : 1;
        return a.name.localeCompare(b.name);
      });
      for (const entry of entries) {
        const rel = relBase ? relBase + "/" + entry.name : entry.name;
        if (entry.type === "dir") await walk(entry.path, rel);
        else out.push({ remotePath: entry.path, relPath: rel, size: Number(entry.size) || 0 });
      }
    }
    await walk(rootPath || "", "");
    return out;
  }

  function setZipUI(busy, msg, pct) {
    state.zipping = busy;
    els.zipBox.hidden = false;
    if (msg) els.zipStatus.textContent = msg;
    if (typeof pct === "number") els.zipProgress.value = Math.max(0, Math.min(100, pct));
    els.zipCancelBtn.hidden = !busy;
    els.downloadCurrentBtn.disabled = !state.connected || busy;
    document.querySelectorAll("[data-action='download-zip'],[data-tree-zip]").forEach(function (b) {
      b.disabled = busy;
    });
  }

  async function downloadFolderZip(folderPath) {
    if (!state.connected || state.zipping) return;
    const label = sanitizeFileLabel(folderPath ? basenameRemote(folderPath) : "files");
    const controller = (typeof AbortController !== "undefined") ? new AbortController() : null;
    state.zipController = controller;
    setZipUI(true, "Listing " + label + "…", 0);
    try {
      const JSZip = await ensureJSZip();
      const files = await collectFolderFiles(folderPath || "");
      const total = files.reduce(function (s, f) { return s + (f.size || 0); }, 0);
      if (total > 200 * 1024 * 1024 &&
          !confirm(label + " is " + formatSize(total) + " across " + files.length +
                   " file(s). The browser builds the .zip in memory, which may take a while or run out of memory. Continue?")) {
        setZipUI(false, "Folder download cancelled.", 0);
        return;
      }

      const zip = new JSZip();
      const targetZip = folderPath ? zip.folder(label) : zip;
      if (!files.length) targetZip.file(".keep", "");

      let doneBytes = 0;
      let nextIndex = 0;
      let completed = 0;
      let downloadError = null;
      const downloadWorker = async function () {
        while (!downloadError) {
          if (controller && controller.signal.aborted) { downloadError = new Error("cancelled"); return; }
          const i = nextIndex++;
          if (i >= files.length) return;
          const f = files[i];
          const pct = total ? Math.round((doneBytes / total) * 50) : Math.round(((completed + 1) / Math.max(1, files.length)) * 50);
          setZipUI(true, "Zipping " + label + ": " + Math.min(completed + 1, files.length) + "/" + files.length + " — " + f.relPath + " (×" + parallelLimit() + " parallel)", pct);
          try {
            const res = await fetch(state.base + "/files/" + encodePath(f.remotePath),
              controller ? { signal: controller.signal } : undefined);
            if (!res.ok) {
              const txt = await res.text();
              throw new Error(sanitize(txt || ("HTTP " + res.status)) + " (HTTP " + res.status + ")");
            }
            const blob = await res.blob();
            targetZip.file(f.relPath, blob);
            doneBytes += blob.size || f.size || 0;
            completed++;
            const donePct = total ? Math.round((doneBytes / total) * 50) : Math.round((completed / Math.max(1, files.length)) * 50);
            setZipUI(true, "Zipping " + label + ": " + completed + "/" + files.length + " done (×" + parallelLimit() + " parallel)", donePct);
          } catch (e) {
            downloadError = (controller && controller.signal.aborted) ? new Error("cancelled") : e;
            return;
          }
        }
      };
      const downloadWorkerCount = Math.max(1, Math.min(parallelLimit(), files.length || 1));
      await Promise.all(Array.from({ length: downloadWorkerCount }, function () { return downloadWorker(); }));
      if (downloadError) throw downloadError;

      setZipUI(true, "Creating " + label + ".zip…", 50);
      const zipBlob = await zip.generateAsync(
        { type: "blob", compression: "STORE" },
        function (meta) {
          const pct = 50 + Math.round((meta.percent || 0) / 2);
          setZipUI(true, "Creating " + label + ".zip… " + Math.round(meta.percent || 0) + "%", pct);
        });

      const url = URL.createObjectURL(zipBlob);
      const a = document.createElement("a");
      a.href = url;
      a.download = label + ".zip";
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(function () { URL.revokeObjectURL(url); }, 10000);
      setZipUI(false, "Downloaded " + label + ".zip (" + formatSize(zipBlob.size) + ", " + files.length + " file(s))", 100);
      setStatus("Downloaded " + label + ".zip", "ok");
    } catch (e) {
      if ((controller && controller.signal.aborted) || (e && e.message === "cancelled")) {
        setZipUI(false, "Folder download cancelled.", 0);
      } else {
        const msg = "Folder download failed: " + sanitize((e && e.message) || e);
        setZipUI(false, msg, 0);
        setStatus(msg, "err");
      }
    } finally {
      state.zipController = null;
    }
  }

  els.downloadCurrentBtn.addEventListener("click", function () {
    downloadFolderZip(state.currentPath);
  });
  els.zipCancelBtn.addEventListener("click", function () {
    if (state.zipController) state.zipController.abort();
  });

  els.fileRows.addEventListener("click", async function (ev) {
    const btn = ev.target.closest("[data-action]");
    if (!btn || !state.connected) return;
    const action = btn.getAttribute("data-action");
    const path = btn.getAttribute("data-path");
    if (action === "open") loadList(path);
    else if (action === "download") download(path);
    else if (action === "download-zip") downloadFolderZip(path);
    else if (action === "delete") {
      const rec = btn.getAttribute("data-type") === "dir" ? "?recursive=1" : "";
      if (!confirm("Delete " + path + " on the server? This cannot be undone.")) return;
      try {
        await api("/files/" + encodePath(path) + rec, { method: "DELETE" });
        setStatus("Deleted " + path, "ok");
        await refresh();
      } catch (e) { setStatus("Delete failed: " + e.message, "err"); }
    } else if (action === "rename") {
      const baseName = path.split("/").pop();
      const parent = path.includes("/") ? path.slice(0, path.lastIndexOf("/")) : "";
      const next = prompt("Rename to:", baseName);
      if (!next || next === baseName) return;
      if (next.includes("/")) { setStatus("New name must not contain “/”.", "err"); return; }
      try {
        await api("/mv", {
          method: "POST", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ from: path, to: joinRemote(parent, next), overwrite: false }),
        });
        setStatus("Renamed.", "ok");
        await refresh();
      } catch (e) { setStatus("Rename failed: " + e.message, "err"); }
    }
  });

  els.newFolderBtn.addEventListener("click", async function () {
    if (!state.connected) return;
    const name = prompt("New folder name (in " + ("/" + state.currentPath) + "):");
    if (!name) return;
    if (name.includes("/")) { setStatus("Folder name must not contain “/”.", "err"); return; }
    const target = joinRemote(state.currentPath, name.trim());
    try {
      await api("/mkdir/" + encodePath(target) + "?parents=1", { method: "POST" });
      setStatus("Created folder " + target, "ok");
      await refresh();
    } catch (e) { setStatus("Create folder failed: " + e.message, "err"); }
  });

  /* ----- upload queue ----- */

  function statusLabel(s) {
    return { queued: "Queued", uploading: "Uploading…", resuming: "Resuming…",
             done: "Done ✓", error: "Error", cancelled: "Cancelled", skipped: "Already on server" }[s] || s;
  }

  function renderQueue() {
    if (!state.queue.length) {
      els.queue.innerHTML = '<li class="muted">Nothing queued yet.</li>';
      return;
    }
    els.queue.innerHTML = state.queue.map(function (it) {
      const pct = it.file.size ? Math.round((it.sent / it.file.size) * 100) : (it.status === "done" ? 100 : 0);
      const cancellable = it.status === "queued" || it.status === "uploading" || it.status === "resuming";
      return '<li class="item">' +
        '<div class="q-head"><span class="q-name">' + escapeHtml(it.rel) + "</span>" +
        '<span class="q-status ' + it.status + '">' + statusLabel(it.status) + "</span></div>" +
        '<div class="q-target">→ /' + escapeHtml(it.target) + "</div>" +
        '<progress max="100" value="' + pct + '" aria-label="Upload progress"></progress>' +
        '<div class="q-meta"><span>' + formatSize(it.sent) + " / " + formatSize(it.file.size) +
        " (" + pct + '%)</span>' +
        (cancellable ? '<button type="button" class="icon-btn danger" data-cancel="' + it.id + '">Cancel</button>' : "") +
        "</div>" +
        (it.error ? '<div class="q-target">' + escapeHtml(it.error) + "</div>" : "") +
        "</li>";
    }).join("");
  }

  els.queue.addEventListener("click", function (ev) {
    const btn = ev.target.closest("[data-cancel]");
    if (!btn) return;
    const id = Number(btn.getAttribute("data-cancel"));
    const it = state.queue.find(function (x) { return x.id === id; });
    if (it && it.controller) it.controller.abort();
  });

  els.clearDoneBtn.addEventListener("click", function () {
    state.queue = state.queue.filter(function (it) {
      return it.status === "queued" || it.status === "uploading" || it.status === "resuming";
    });
    renderQueue();
  });

  async function statRemote(path) {
    const res = await fetch(state.base + "/stat/" + encodePath(path));
    if (res.status === 404) return null;
    const body = await readBody(res);
    if (!res.ok) throw new Error(sanitize((body.json && body.json.error) || ("HTTP " + res.status)));
    return body.json;
  }

  function wait(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }

  async function uploadItem(it) {
    const size = it.file.size;
    try {
      const existing = await statRemote(it.target);
      let offset = 0;
      if (existing && Number(existing.size) === size) {
        it.sent = size; it.status = "skipped"; renderQueue(); return;
      }
      if (existing && Number(existing.size) < size) {
        offset = Number(existing.size);         // resume where the server already is
        it.status = "resuming";
      } else {
        it.status = "uploading";                  // new file, or remote is larger → overwrite
      }
      it.sent = offset; renderQueue();

      if (size === 0) {                            // empty file: one PUT
        const res = await fetch(state.base + "/files/" + encodePath(it.target) + "?parents=1",
          { method: "PUT", body: it.file, signal: it.controller.signal });
        if (!res.ok) { const b = await readBody(res); throw new Error(sanitize((b.json && b.json.error) || ("HTTP " + res.status))); }
        it.sent = 0; it.status = "done"; renderQueue(); return;
      }

      while (offset < size) {
        if (it.controller.signal.aborted) throw new Error("cancelled");
        const end = Math.min(offset + effectiveChunkSize(), size);
        const chunk = it.file.slice(offset, end);
        const isFirst = offset === 0;
        const url = state.base + "/files/" + encodePath(it.target) + (isFirst ? "?parents=1" : "?op=append");
        const method = isFirst ? "PUT" : "POST";

        let lastErr = null, stored = false;
        for (let attempt = 0; attempt < 3 && !stored; attempt++) {
          try {
            const res = await fetch(url, { method: method, body: chunk, signal: it.controller.signal });
            if (!res.ok) {
              const b = await readBody(res);
              throw new Error(sanitize((b.json && b.json.error) || ("HTTP " + res.status)));
            }
            stored = true;
          } catch (e) {
            if (e.name === "AbortError" || it.controller.signal.aborted) throw new Error("cancelled");
            lastErr = e;
            if (attempt < 2) {
              await wait(1000 * (attempt + 1));
              // Did the server actually store this chunk despite the error?
              try {
                const st = await statRemote(it.target);
                if (st && Number(st.size) === end) stored = true;
              } catch (e2) { /* keep retrying the chunk */ }
            }
          }
        }
        if (!stored) throw lastErr || new Error("Upload failed.");
        offset = end; it.sent = offset; renderQueue();
      }
      it.status = "done";
    } catch (e) {
      if (e.message === "cancelled" || it.controller.signal.aborted) it.status = "cancelled";
      else { it.status = "error"; it.error = e.message; }
    }
    renderQueue();
  }

  function scheduleUploads() {
    while (state.activeWorkers < parallelLimit() &&
           state.queue.some(function (it) { return it.status === "queued"; })) {
      state.uploading = true;
      state.activeWorkers++;
      runUploadWorker();
    }
  }
  async function runUploadWorker() {
    try {
      while (true) {
        if (state.activeWorkers > parallelLimit()) break;
        const it = state.queue.find(function (x) { return x.status === "queued"; });
        if (!it) break;
        it.status = "uploading";
        renderQueue();
        await uploadItem(it);
      }
    } finally {
      state.activeWorkers--;
      if (state.queue.some(function (x) { return x.status === "queued"; })) {
        scheduleUploads();
      } else if (state.activeWorkers === 0) {
        state.uploading = false;
        renderQueue();
        refresh();
      }
    }
  }
  function processQueue() {
    if (state.queue.some(function (it) { return it.status === "queued"; })) scheduleUploads();
  }

  function enqueue(items) {
    if (!state.connected) { setStatus("Connect to the server first, then add files.", "err"); return; }
    if (!items.length) return;
    const dest = state.currentPath;
    let added = 0;
    for (const item of items) {
      const target = joinRemote(dest, item.rel);
      const dup = state.queue.some(function (x) {
        return x.target === target && (x.status === "queued" || x.status === "uploading" || x.status === "resuming");
      });
      if (dup) continue;
      state.queue.push({
        id: state.nextId++, file: item.file, rel: item.rel, target: target,
        status: "queued", sent: 0, error: null,
        controller: ("AbortController" in window) ? new AbortController() : { signal: {}, abort: function () {} },
      });
      added++;
    }
    renderQueue();
    if (added) processQueue();
  }

  /* ----- picking files / folders ----- */

  function requireConnected() {
    if (!state.connected) { setStatus("Connect to the server first, then add files.", "err"); return false; }
    return true;
  }
  els.chooseFilesBtn.addEventListener("click", function () { if (requireConnected()) els.fileInput.click(); });
  els.chooseFolderBtn.addEventListener("click", function () { if (requireConnected()) els.folderInput.click(); });

  function itemsFromFiles(fileList) {
    return Array.from(fileList || []).map(function (f) {
      return { file: f, rel: f.webkitRelativePath || f.name };
    }).filter(function (i) { return i.rel; });
  }
  els.fileInput.addEventListener("change", function () {
    enqueue(itemsFromFiles(els.fileInput.files));
    els.fileInput.value = "";
  });
  els.folderInput.addEventListener("change", function () {
    enqueue(itemsFromFiles(els.folderInput.files));
    els.folderInput.value = "";
  });

  /* ----- drag & drop (files, folders, and whole-page drops) ----- */

  function entryFile(entry) {
    return new Promise(function (res, rej) { entry.file(res, rej); });
  }
  function readEntries(reader) {
    return new Promise(function (res, rej) { reader.readEntries(res, rej); });
  }
  async function collectEntry(entry, out) {
    if (entry.isFile) {
      const file = await entryFile(entry);
      out.push({ file: file, rel: entry.fullPath.replace(/^\/+/, "") });
    } else if (entry.isDirectory) {
      const reader = entry.createReader();
      let batch;
      do {
        batch = await readEntries(reader);   // readEntries returns ≤100 at a time
        for (const child of batch) await collectEntry(child, out);
      } while (batch.length);
    }
  }
  async function itemsFromDrop(ev) {
    const dt = ev.dataTransfer;
    const entries = [];
    if (dt.items && dt.items.length && typeof dt.items[0].webkitGetAsEntry === "function") {
      for (const item of Array.from(dt.items)) {
        const entry = item.webkitGetAsEntry();
        if (entry) entries.push(entry);
      }
    }
    if (entries.length) {
      const out = [];
      for (const e of entries) await collectEntry(e, out);
      return out;
    }
    return itemsFromFiles(dt.files);
  }

  let dragDepth = 0;
  window.addEventListener("dragenter", function (ev) {
    if (!ev.dataTransfer || !Array.from(ev.dataTransfer.types || []).includes("Files")) return;
    dragDepth++; document.body.classList.add("dragging-upload");
    els.dropzone.classList.add("drag-over");
  });
  window.addEventListener("dragleave", function () {
    dragDepth = Math.max(0, dragDepth - 1);
    if (dragDepth === 0) {
      document.body.classList.remove("dragging-upload");
      els.dropzone.classList.remove("drag-over");
    }
  });
  window.addEventListener("dragover", function (ev) { ev.preventDefault(); });
  window.addEventListener("drop", function (ev) { ev.preventDefault(); });
  els.dropzone.addEventListener("drop", async function (ev) {
    ev.preventDefault();
    dragDepth = 0;
    document.body.classList.remove("dragging-upload");
    els.dropzone.classList.remove("drag-over");
    if (!requireConnected()) return;
    try { enqueue(await itemsFromDrop(ev)); }
    catch (e) { setStatus("Could not read the dropped files: " + e.message, "err"); }
  });
  els.dropzone.addEventListener("keydown", function (ev) {
    if (ev.key === "Enter" || ev.key === " ") { ev.preventDefault(); if (requireConnected()) els.fileInput.click(); }
  });

  /* ----- remembered connection ----- */

  renderBreadcrumbs();
  renderQueue();
  let savedUrl = null, savedToken = null;
  try {
    savedUrl = localStorage.getItem("filegate.url");
    savedToken = localStorage.getItem("filegate.token");
  } catch (e) { /* ignore */ }
  if (savedUrl && savedToken) {
    els.url.value = savedUrl; els.token.value = savedToken; els.remember.checked = true;
    connect();
  } else if (savedUrl) {
    els.url.value = savedUrl;
  }
}

if (typeof document !== "undefined") {
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", initApp);
  else initApp();
}
if (typeof module !== "undefined" && module.exports) {
  module.exports = { normalizeConnection, encodePath, joinRemote, formatSize, escapeHtml, basenameRemote, sanitizeFileLabel, indexTreeFolderSizes, normalizeParallel };
}
