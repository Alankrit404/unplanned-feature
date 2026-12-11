// Package server implements the HTTP API that exposes the served folder.
//
// Every endpoint lives under /<token>/... so the API link itself carries the
// credential. Authorization is also accepted through the Authorization or
// X-Api-Key headers for clients that can set headers.
package server

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filegate/internal/audit"
	"filegate/internal/filestore"
)

// Options wires the server to its dependencies.
type Options struct {
	Store   *filestore.Store
	Audit   *audit.Logger
	Token   string
	Root    string
	Started time.Time
	MaxBody int64 // 0 = unlimited
	Touch   func(abs string)
}

// Server serves the file API.
type Server struct {
	opts    Options
	started time.Time
}

// New builds a Server.
func New(o Options) *Server {
	return &Server{opts: o, started: time.Now()}
}

// TouchRecorder is implemented by the watcher so it can ignore changes that
// the API itself caused.
type TouchRecorder func(abs string)

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

// ServeHTTP routes one request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w, status: 0}
	start := time.Now()

	// Permissive CORS so browser-based agents can call the API too.
	sw.Header().Set("Access-Control-Allow-Origin", "*")
	sw.Header().Set("Access-Control-Allow-Methods", "GET, PUT, POST, DELETE, HEAD, OPTIONS")
	sw.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key, If-Match, Range")
	if r.Method == http.MethodOptions {
		sw.WriteHeader(http.StatusNoContent)
		return
	}

	path := strings.Trim(r.URL.Path, "/")
	segs := splitPath(path)

	if path == "" || segs[0] == "health" {
		if r.Method == http.MethodGet {
			writeJSON(sw, http.StatusOK, map[string]any{
				"service":  "filegate",
				"status":   "ok",
				"uptime_s": int(time.Since(s.started).Seconds()),
				"hint":     "use /<token>/... with the token from your startup URL",
			})
			return
		}
		writeErr(sw, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	authed, rest := s.authenticate(r, segs)
	if !authed {
		s.record(r, sw, "auth", "", http.StatusUnauthorized, time.Since(start), "")
		writeErr(sw, http.StatusUnauthorized, "invalid or missing token")
		return
	}

	switch {
	case rest[0] == "files":
		s.handleFiles(sw, r, strings.Join(rest[1:], "/"), start)
	case rest[0] == "ls":
		s.handleList(sw, r, strings.Join(rest[1:], "/"), start)
	case rest[0] == "tree":
		s.handleTree(sw, r, strings.Join(rest[1:], "/"), start)
	case rest[0] == "stat":
		s.handleStat(sw, r, strings.Join(rest[1:], "/"), start)
	case rest[0] == "mkdir":
		s.handleMkdir(sw, r, strings.Join(rest[1:], "/"), start)
	case rest[0] == "mv" || rest[0] == "move":
		s.handleMove(sw, r, start)
	case rest[0] == "search":
		s.handleSearch(sw, r, start)
	case rest[0] == "audit":
		s.handleAudit(sw, r, start)
	case rest[0] == "tools" || rest[0] == "openapi.json":
		s.handleDocs(sw, r, start)
	case rest[0] == "info":
		s.handleInfo(sw, r, start)
	default:
		writeErr(sw, http.StatusNotFound, "unknown endpoint: "+rest[0])
	}
}

func splitPath(p string) []string {
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// authenticate checks the token in the path or a header and returns the
// remaining path segments after the token.
func (s *Server) authenticate(r *http.Request, segs []string) (bool, []string) {
	if len(segs) > 0 && secretEqual(segs[0], s.opts.Token) {
		if len(segs) == 1 {
			return true, []string{"info"}
		}
		return true, segs[1:]
	}
	if h := r.Header.Get("Authorization"); h != "" {
		h = strings.TrimSpace(h)
		h = strings.TrimPrefix(h, "Bearer ")
		h = strings.TrimPrefix(h, "Token ")
		if secretEqual(strings.TrimSpace(h), s.opts.Token) {
			if len(segs) == 0 {
				return true, []string{"info"}
			}
			return true, segs
		}
	}
	if h := r.Header.Get("X-Api-Key"); h != "" {
		if secretEqual(strings.TrimSpace(h), s.opts.Token) {
			if len(segs) == 0 {
				return true, []string{"info"}
			}
			return true, segs
		}
	}
	return false, nil
}

func secretEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// targetPath resolves the path for an endpoint, honouring ?p=<base64url> for
// paths that do not survive URL encoding.
func (s *Server) targetPath(r *http.Request, urlPath string) (string, error) {
	if enc := r.URL.Query().Get("p"); enc != "" {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(enc, "="))
		if err != nil {
			raw2, err2 := base64.StdEncoding.DecodeString(enc)
			if err2 != nil {
				return "", errors.New("invalid base64 in ?p=")
			}
			raw = raw2
		}
		urlPath = string(raw)
	}
	if urlPath == "" {
		return "", nil
	}
	if _, err := s.opts.Store.Resolve(urlPath); err != nil {
		return "", err
	}
	return urlPath, nil
}

func (s *Server) absPath(urlPath string) (string, error) {
	return s.opts.Store.Resolve(urlPath)
}

// ---------- endpoints ----------

// handleFiles serves GET (read), PUT (replace), POST (edit op), DELETE.
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.readFile(w, r, urlPath, start)
	case http.MethodPut:
		s.writeFile(w, r, urlPath, "put", start)
	case http.MethodPost:
		s.writeFile(w, r, urlPath, "", start)
	case http.MethodDelete:
		s.deletePath(w, r, urlPath, start)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed on /files")
	}
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	abs, err := s.opts.Store.Resolve(rel)
	if err != nil {
		writeErr(w, statusFor(err), err.Error())
		return
	}
	f, meta, err := s.opts.Store.Open(rel)
	if err != nil {
		writeErr(w, statusFor(err), err.Error())
		s.record(r, w, "read", rel, statusFor(err), time.Since(start), "")
		return
	}
	defer f.Close()

	q := r.URL.Query()
	encoding := strings.ToLower(q.Get("encoding"))
	offset := int64(-1)
	length := int64(-1)
	if v := q.Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	if v := q.Get("length"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "length must be a non-negative integer")
			return
		}
		length = n
	}
	if offset > meta.Size {
		writeErr(w, http.StatusRequestedRangeNotSatisfiable, fmt.Sprintf("offset %d is past end of file (size %d)", offset, meta.Size))
		return
	}

	var body io.ReadSeeker = f
	if offset >= 0 || length >= 0 {
		if offset < 0 {
			offset = 0
		}
		if length < 0 || offset+length > meta.Size {
			length = meta.Size - offset
		}
		body = io.NewSectionReader(f, offset, length)
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}

	w.Header().Set("ETag", `"`+meta.ETag+`"`)
	w.Header().Set("X-File-Size", strconv.FormatInt(meta.Size, 10))
	w.Header().Set("X-File-Mtime", meta.MTime.UTC().Format(time.RFC3339Nano))
	w.Header().Set("X-File-Mode", meta.Mode)
	w.Header().Set("X-File-Path", meta.Path)
	w.Header().Set("Accept-Ranges", "bytes")

	if encoding == "base64" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Encoding", "base64")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		enc := base64.NewEncoder(base64.StdEncoding, w)
		if _, err := io.Copy(enc, body); err != nil {
			return
		}
		_ = enc.Close()
		s.record(r, w, "read", rel, http.StatusOK, time.Since(start), "base64")
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, filepath.Base(abs), meta.MTime, body)
	s.record(r, w, "read", rel, http.StatusOK, time.Since(start), "")
}

// WriteEnvelope is the JSON body form of an edit.
type WriteEnvelope struct {
	Op       string `json:"op"`
	Offset   int64  `json:"offset"`
	Length   int64  `json:"length"`
	Data     string `json:"data"`
	Encoding string `json:"encoding"`
	IfMatch  string `json:"if_match"`
	Parents  *bool  `json:"parents"`
	Mode     string `json:"mode"`
}

func (s *Server) writeFile(w http.ResponseWriter, r *http.Request, urlPath, defaultKind string, start time.Time) {
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()

	req := filestore.WriteRequest{
		Op:      filestore.OpPut,
		Parents: q.Get("parents") != "0", // create missing parent dirs by default
		IfMatch: q.Get("if_match"),
	}
	if req.IfMatch == "" {
		req.IfMatch = r.Header.Get("If-Match")
	}

	var bodyReader io.Reader = r.Body
	isJSON := strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json")
	opSpecified := defaultKind != ""

	if isJSON {
		dec := json.NewDecoder(io.LimitReader(r.Body, 512<<20))
		var env WriteEnvelope
		if err := dec.Decode(&env); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		if env.Op != "" {
			req.Op = filestore.WriteOp(env.Op)
			opSpecified = true
		} else if defaultKind != "" {
			req.Op = filestore.WriteOp(defaultKind)
		}
		req.Offset = env.Offset
		req.Length = env.Length
		if env.IfMatch != "" {
			req.IfMatch = env.IfMatch
		}
		if env.Parents != nil {
			req.Parents = *env.Parents
		}
		if env.Mode != "" {
			mode, err := strconv.ParseUint(env.Mode, 8, 32)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "mode must be octal, e.g. \"644\"")
				return
			}
			req.Mode = os.FileMode(mode)
			req.HasMode = true
		}
		data := []byte(env.Data)
		if env.Encoding == "base64" || env.Encoding == "b64" {
			raw, derr := base64.StdEncoding.DecodeString(env.Data)
			if derr != nil {
				raw2, derr2 := base64.RawURLEncoding.DecodeString(env.Data)
				if derr2 != nil {
					writeErr(w, http.StatusBadRequest, "invalid base64 in data field")
					return
				}
				raw = raw2
			}
			data = raw
		}
		bodyReader = strings.NewReader(string(data))
	} else {
		// Raw body form: op comes from the query string.
		if v := q.Get("op"); v != "" {
			req.Op = filestore.WriteOp(v)
			opSpecified = true
		} else if defaultKind != "" {
			req.Op = filestore.WriteOp(defaultKind)
		}
		if v := q.Get("offset"); v != "" {
			n, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil || n < 0 {
				writeErr(w, http.StatusBadRequest, "offset must be a non-negative integer")
				return
			}
			req.Offset = n
		}
		if v := q.Get("length"); v != "" {
			n, perr := strconv.ParseInt(v, 10, 64)
			if perr != nil || n < 0 {
				writeErr(w, http.StatusBadRequest, "length must be a non-negative integer")
				return
			}
			req.Length = n
		}
		if v := q.Get("mode"); v != "" {
			mode, perr := strconv.ParseUint(v, 8, 32)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "mode must be octal, e.g. 644")
				return
			}
			req.Mode = os.FileMode(mode)
			req.HasMode = true
		}
	}

	if s.opts.MaxBody > 0 {
		if r.ContentLength > s.opts.MaxBody {
			writeErr(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("body is larger than the configured maximum of %d bytes", s.opts.MaxBody))
			return
		}
		bodyReader = &limitedBody{r: bodyReader, remaining: s.opts.MaxBody}
	}
	req.Reader = bodyReader

	if !opSpecified {
		writeErr(w, http.StatusBadRequest, "specify the edit with ?op=put|append|insert|overwrite or a JSON body containing \"op\"")
		return
	}
	switch req.Op {
	case filestore.OpPut, filestore.OpAppend, filestore.OpInsert, filestore.OpOverwrite:
	default:
		writeErr(w, http.StatusBadRequest, `unknown op "`+string(req.Op)+`" (expected put, append, insert or overwrite)`)
		return
	}

	res, werr := s.opts.Store.Write(rel, req)
	if werr != nil {
		code := statusFor(werr)
		if mm, ok := werr.(*filestore.ETagMismatchError); ok {
			w.Header().Set("X-Current-Etag", mm.Current)
			writeErr(w, http.StatusPreconditionFailed, fmt.Sprintf("file changed since your copy (current etag %s); re-read it and retry", mm.Current))
		} else {
			writeErr(w, code, werr.Error())
		}
		s.record(r, w, "write", rel, code, time.Since(start), string(req.Op))
		return
	}

	if abs, aerr := s.opts.Store.Resolve(rel); aerr == nil && s.opts.Touch != nil {
		s.opts.Touch(abs)
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	s.record(r, w, "write", rel, status, time.Since(start), string(req.Op))
	writeJSON(w, status, res)
}

func (s *Server) deletePath(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "a path is required")
		return
	}
	recursive := r.URL.Query().Get("recursive") == "1" || r.URL.Query().Get("recursive") == "true"
	if err := s.opts.Store.Remove(rel, recursive); err != nil {
		code := statusFor(err)
		writeErr(w, code, err.Error())
		s.record(r, w, "delete", rel, code, time.Since(start), "")
		return
	}
	if abs, aerr := s.opts.Store.Resolve(rel); aerr == nil && s.opts.Touch != nil {
		s.opts.Touch(abs)
	}
	s.record(r, w, "delete", rel, http.StatusOK, time.Since(start), "")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": rel, "recursive": recursive})
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	depth := 0
	if v := r.URL.Query().Get("depth"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "depth must be a non-negative integer")
			return
		}
		depth = n
	}
	entries, lerr := s.opts.Store.List(rel, filestore.ListOptions{Depth: depth, Glob: r.URL.Query().Get("glob")})
	if lerr != nil {
		code := statusFor(lerr)
		writeErr(w, code, lerr.Error())
		s.record(r, w, "list", rel, code, time.Since(start), "")
		return
	}
	s.record(r, w, "list", rel, http.StatusOK, time.Since(start), fmt.Sprintf("%d entries", len(entries)))
	writeJSON(w, http.StatusOK, map[string]any{"path": rel, "count": len(entries), "entries": entries})
}

func (s *Server) handleTree(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	depth := 2
	if v := r.URL.Query().Get("depth"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "depth must be a non-negative integer")
			return
		}
		depth = n
	}
	node, terr := s.opts.Store.Tree(rel, depth)
	if terr != nil {
		code := statusFor(terr)
		writeErr(w, code, terr.Error())
		s.record(r, w, "tree", rel, code, time.Since(start), "")
		return
	}
	s.record(r, w, "tree", rel, http.StatusOK, time.Since(start), "")
	writeJSON(w, http.StatusOK, node)
}

func (s *Server) handleStat(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	meta, merr := s.opts.Store.Stat(rel)
	if merr != nil {
		code := statusFor(merr)
		writeErr(w, code, merr.Error())
		s.record(r, w, "stat", rel, code, time.Since(start), "")
		return
	}
	s.record(r, w, "stat", rel, http.StatusOK, time.Since(start), "")
	writeJSON(w, http.StatusOK, meta)
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request, urlPath string, start time.Time) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	rel, err := s.targetPath(r, urlPath)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "a directory path is required")
		return
	}
	parents := r.URL.Query().Get("parents") != "0"
	existOK := r.URL.Query().Get("exist_ok") != "0"

	// Report accurately whether the directory was created: MkdirAll succeeds
	// silently on an existing directory, which would otherwise be reported as
	// a creation.
	if meta, err := s.opts.Store.Stat(rel); err == nil {
		if meta.Dir {
			if !existOK {
				writeErr(w, http.StatusConflict, "directory already exists")
				s.record(r, w, "mkdir", rel, http.StatusConflict, time.Since(start), "existed")
				return
			}
			s.record(r, w, "mkdir", rel, http.StatusOK, time.Since(start), "existed")
			writeJSON(w, http.StatusOK, map[string]any{"path": rel, "created": false})
			return
		}
		writeErr(w, http.StatusConflict, "path exists and is not a directory")
		s.record(r, w, "mkdir", rel, http.StatusConflict, time.Since(start), "not a directory")
		return
	}
	if err := s.opts.Store.Mkdir(rel, parents); err != nil {
		code := statusFor(err)
		writeErr(w, code, err.Error())
		s.record(r, w, "mkdir", rel, code, time.Since(start), "")
		return
	}
	if abs, aerr := s.opts.Store.Resolve(rel); aerr == nil && s.opts.Touch != nil {
		s.opts.Touch(abs)
	}
	s.record(r, w, "mkdir", rel, http.StatusCreated, time.Since(start), "")
	writeJSON(w, http.StatusCreated, map[string]any{"path": rel, "created": true})
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request, start time.Time) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	q := r.URL.Query()
	from := q.Get("from")
	to := q.Get("to")
	overwrite := q.Get("overwrite") == "1" || q.Get("overwrite") == "true"

	if strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") && from == "" {
		var body struct {
			From      string `json:"from"`
			To        string `json:"to"`
			Overwrite *bool  `json:"overwrite"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		from, to = body.From, body.To
		if body.Overwrite != nil {
			overwrite = *body.Overwrite
		}
	}
	if from == "" || to == "" {
		writeErr(w, http.StatusBadRequest, "from and to are required (JSON body or query params)")
		return
	}
	res, err := s.opts.Store.Move(from, to, overwrite)
	if err != nil {
		code := statusFor(err)
		writeErr(w, code, err.Error())
		s.record(r, w, "move", from+" -> "+to, code, time.Since(start), "")
		return
	}
	if abs, aerr := s.opts.Store.Resolve(to); aerr == nil && s.opts.Touch != nil {
		s.opts.Touch(abs)
	}
	if abs, aerr := s.opts.Store.Resolve(from); aerr == nil && s.opts.Touch != nil {
		s.opts.Touch(abs)
	}
	s.record(r, w, "move", from+" -> "+to, http.StatusOK, time.Since(start), "")
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request, start time.Time) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	q := r.URL.Query()
	p := filestore.SearchParams{
		Query:      q.Get("q"),
		Path:       q.Get("path"),
		Glob:       q.Get("glob"),
		Regex:      q.Get("regex") == "1" || q.Get("regex") == "true",
		IgnoreCase: q.Get("ignore_case") == "1" || q.Get("ignore_case") == "true",
		Mode:       q.Get("mode"),
		Context:    1,
	}
	if v := q.Get("max"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "max must be a non-negative integer")
			return
		}
		p.MaxResults = n
	}
	if v := q.Get("max_files"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "max_files must be a non-negative integer")
			return
		}
		p.MaxFiles = n
	}
	if v := q.Get("max_file_size"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "max_file_size must be a non-negative integer of bytes")
			return
		}
		p.MaxFileSize = n
	}
	if v := q.Get("context"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "context must be a non-negative integer")
			return
		}
		p.Context = n
	}
	if v := q.Get("ignore"); v != "" {
		for _, frag := range strings.Split(v, ",") {
			if frag = strings.TrimSpace(frag); frag != "" {
				p.Ignore = append(p.Ignore, frag)
			}
		}
	}
	res, err := s.opts.Store.Search(p)
	if err != nil {
		code := statusFor(err)
		writeErr(w, code, err.Error())
		s.record(r, w, "search", p.Path, code, time.Since(start), p.Query)
		return
	}
	s.record(r, w, "search", p.Path, http.StatusOK, time.Since(start), p.Query)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, start time.Time) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	n := 200
	if v := r.URL.Query().Get("n"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed < 0 {
			writeErr(w, http.StatusBadRequest, "n must be a non-negative integer")
			return
		}
		n = parsed
	}
	events := s.opts.Audit.Tail(n)
	writeJSON(w, http.StatusOK, map[string]any{"file": s.opts.Audit.Path(), "count": len(events), "events": events})
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request, start time.Time) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	name := splitPath(strings.Trim(r.URL.Path, "/"))
	last := name[len(name)-1]
	base := s.baseURL(r)
	var payload any
	if last == "openapi.json" {
		payload = openAPISpec(base)
	} else {
		payload = toolGuide(base, s.opts.Root)
	}
	s.record(r, w, "docs", last, http.StatusOK, time.Since(start), "")
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request, start time.Time) {
	writeJSON(w, http.StatusOK, map[string]any{
		"service":   "filegate",
		"root":      s.opts.Root,
		"endpoints": []string{"files", "ls", "tree", "stat", "mkdir", "mv", "search", "audit", "tools", "openapi.json", "info", "health"},
		"auth":      "token is the first path segment: /<token>/files/<path> (or Authorization: Bearer <token>)",
		"docs":      "/<token>/tools",
	})
}

// record writes one audit event for a request.
func (s *Server) record(r *http.Request, w http.ResponseWriter, kind, rel string, status int, dur time.Duration, detail string) {
	if s.opts.Audit == nil {
		return
	}
	path := rel
	if path == "" {
		path = r.URL.Path
	}
	ev := audit.Event{
		Source: "api",
		Kind:   kind,
		Method: r.Method,
		Path:   path,
		Status: status,
		DurMS:  dur.Milliseconds(),
		Client: clientIP(r),
		Detail: detail,
	}
	if sw, ok := w.(*statusWriter); ok && sw.bytes > 0 {
		ev.Bytes = sw.bytes
	}
	s.opts.Audit.Log(ev)
}

func clientIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if i := strings.Index(fwd, ","); i > 0 {
			return strings.TrimSpace(fwd[:i])
		}
		return strings.TrimSpace(fwd)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "status": strconv.Itoa(status)})
}

// errBodyTooLarge is returned by the body limiter when a request exceeds the
// configured --max-upload size.
var errBodyTooLarge = errors.New("request body exceeds the configured maximum")

// limitedBody stops a request body after n bytes so an oversized upload can
// never be written into the file it targets.
type limitedBody struct {
	r         io.Reader
	remaining int64
}

func (l *limitedBody) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// statusFor maps store errors onto HTTP status codes.
func statusFor(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, filestore.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, filestore.ErrExists):
		return http.StatusConflict
	case errors.Is(err, filestore.ErrNotEmpty):
		return http.StatusConflict
	case errors.Is(err, filestore.ErrIsDir):
		return http.StatusBadRequest
	case errors.Is(err, filestore.ErrNotDir):
		return http.StatusBadRequest
	case errors.Is(err, filestore.ErrOutside), errors.Is(err, filestore.ErrBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, filestore.ErrBadOffset):
		return http.StatusRequestedRangeNotSatisfiable
	}
	var mm *filestore.ETagMismatchError
	if errors.As(err, &mm) {
		return http.StatusPreconditionFailed
	}
	if errors.Is(err, errBodyTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	if os.IsNotExist(err) {
		return http.StatusNotFound
	}
	if os.IsPermission(err) {
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}
