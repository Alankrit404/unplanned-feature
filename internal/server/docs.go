package server

import (
	"net/http"
	"strings"
)

// baseURL derives the API base (including the token) from the request, so the
// published specs always point at the URL the bot was actually given.
func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if xf := strings.ToLower(r.Header.Get("X-Forwarded-Proto")); xf == "http" || xf == "https" {
		scheme = xf
	}
	host := r.Host
	if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
		if i := strings.Index(xf, ","); i > 0 {
			xf = strings.TrimSpace(xf[:i])
		}
		host = strings.TrimSpace(xf)
	}
	return scheme + "://" + host + "/" + s.opts.Token
}

// BotPromptText is the paste-ready prompt that teaches a chatbot how to drive
// this API. It is served from /tools and written to disk at startup.
func BotPromptText(baseURL, root string) string {
	return `You have filesystem access through a REST API. Its base URL (which already contains the credential) is:

  ` + baseURL + `

Every path below is appended to that base URL. The token is the first path segment, so a request looks like:
  GET ` + baseURL + `/files/README.md
All responses are JSON unless stated otherwise. Binary files are handled with ?encoding=base64 or base64 bodies.

WHAT YOU CAN DO
  List a folder        GET  /files?depth=1&glob=*.go      (use /ls/<path>, same thing)
  See the whole tree   GET  /tree?depth=3
  Read a file          GET  /files/<path>
                       Optional: ?offset=100&length=500 (partial read), ?encoding=base64 (binary), Range header
  Metadata / etag      GET  /stat/<path>
  Create a folder      POST /mkdir/<path>
  Replace a file       PUT  /files/<path>                 (raw body, replaces everything)
  Append               POST /files/<path>?op=append       (raw body)
  Insert at offset     POST /files/<path>?op=insert&offset=42
                       (shifts the existing tail to the right, nothing is lost)
  Overwrite a range    POST /files/<path>?op=overwrite&offset=42&length=7
  JSON form of edits   POST /files/<path>  {"op":"insert","offset":42,"data":"...","encoding":"text|base64"}
  Rename / move        POST /mv  {"from":"a.txt","to":"dir/b.txt","overwrite":true}
  Delete               DELETE /files/<path>?recursive=1
  Search content       GET  /search?q=needle&glob=*.go&context=2&max=50
                       (add regex=1, ignore_case=1, path=subdir, ignore=.git,node_modules, mode=files)
  Read the audit log   GET  /audit?n=100

RULES FOR EDITING (follow these exactly)
1. Never blind-write. Read the file first and remember the "etag" value from the response headers
   (ETag header, or the etag field of /stat).
2. Send that etag back as If-Match on any write (header If-Match: <etag>, ?if_match=<etag>,
   or "if_match" in the JSON body). If the file changed in the meantime you get HTTP 412 with the
   current etag in X-Current-Etag: re-read the file and rebuild your edit.
3. Prefer op=insert / op=overwrite for small changes instead of rewriting whole files: they are
   exact, cheap, and never truncate the tail of the file.
4. Parent folders are created automatically; pass parents=0 if you want an error instead.
5. Deleting needs ?recursive=1 for non-empty folders.
6. Paths are relative to the served folder: ` + root + `
   A missing file returns 404, an existing destination returns 409.

ERRORS
  400 bad request, 401 bad token, 404 not found, 409 conflict (already exists / not empty),
  412 etag mismatch (someone changed the file - re-read and retry), 416 offset outside the file.
  Every error body is {"error": "..."}.

Start by listing the folder (GET /tree?depth=2) to see what you are working with.`
}

// toolGuide returns the JSON self-description served at /tools.
func toolGuide(baseURL, root string) map[string]any {
	return map[string]any{
		"service":       "filegate",
		"root":          root,
		"base_url":      baseURL,
		"auth":          "The master token is already embedded in base_url as the first path segment. You may also send it as 'Authorization: Bearer <token>' or 'X-Api-Key: <token>'.",
		"transport":     "HTTP/1.1 and HTTP/2, JSON responses, keep-alive supported",
		"system_prompt": BotPromptText(baseURL, root),
		"endpoints": []map[string]any{
			{"method": "GET", "path": "/files/{path}", "purpose": "Read a whole or partial file", "params": "offset, length, encoding=base64, Range header"},
			{"method": "PUT", "path": "/files/{path}", "purpose": "Replace a file atomically", "params": "if_match, parents=1, mode=644"},
			{"method": "POST", "path": "/files/{path}", "purpose": "append / insert / overwrite in place", "params": "op=append|insert|overwrite, offset, length, if_match"},
			{"method": "DELETE", "path": "/files/{path}", "purpose": "Delete a file or folder", "params": "recursive=1"},
			{"method": "GET", "path": "/ls/{path}", "purpose": "List a folder", "params": "depth, glob"},
			{"method": "GET", "path": "/tree/{path}", "purpose": "Recursive listing", "params": "depth"},
			{"method": "GET", "path": "/stat/{path}", "purpose": "Size, mtime, etag", "params": ""},
			{"method": "POST", "path": "/mkdir/{path}", "purpose": "Create a folder", "params": "parents=1, exist_ok=1"},
			{"method": "POST", "path": "/mv", "purpose": "Rename or move", "params": "from, to, overwrite"},
			{"method": "GET", "path": "/search", "purpose": "Grep content or find files", "params": "q, path, glob, regex, ignore_case, context, max, max_files, max_file_size, ignore, mode=content|files"},
			{"method": "GET", "path": "/audit", "purpose": "Recent activity log", "params": "n"},
			{"method": "GET", "path": "/health", "purpose": "Liveness check (no auth needed)", "params": ""},
		},
		"edit_protocol": []string{
			"Read the file and note its ETag.",
			"Send the ETag back as If-Match on writes; 412 means re-read and retry.",
			"Use op=insert or op=overwrite for targeted edits.",
		},
	}
}

// openAPISpec returns an OpenAPI 3.0 document for the live API.
func openAPISpec(base string) map[string]any {
	fileGet := map[string]any{
		"summary": "Read a file (whole or partial)",
		"parameters": []map[string]any{
			{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
			{"name": "offset", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "length", "in": "query", "schema": map[string]any{"type": "integer"}},
			{"name": "encoding", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"text", "base64"}}},
		},
		"responses": map[string]any{
			"200": map[string]any{"description": "File bytes; ETag, X-File-Size, X-File-Mtime headers"},
			"404": map[string]any{"description": "Not found"},
		},
	}
	editParams := []map[string]any{
		{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
		{"name": "op", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"put", "append", "insert", "overwrite"}}},
		{"name": "offset", "in": "query", "schema": map[string]any{"type": "integer"}},
		{"name": "length", "in": "query", "schema": map[string]any{"type": "integer"}},
		{"name": "if_match", "in": "query", "schema": map[string]any{"type": "string"}},
		{"name": "parents", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"0", "1"}}},
		{"name": "If-Match", "in": "header", "schema": map[string]any{"type": "string"}},
	}
	writeBody := map[string]any{
		"required": false,
		"content": map[string]any{
			"application/json": map[string]any{"schema": map[string]any{"type": "object", "properties": map[string]any{
				"op":       map[string]any{"type": "string"},
				"offset":   map[string]any{"type": "integer"},
				"length":   map[string]any{"type": "integer"},
				"data":     map[string]any{"type": "string"},
				"encoding": map[string]any{"type": "string", "enum": []string{"text", "base64"}},
				"if_match": map[string]any{"type": "string"},
			}}},
			"application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}},
		},
	}
	// jsonObj is the small JSON response description used throughout the spec.
	jsonObj := func(desc string) map[string]any {
		return map[string]any{
			"description": desc,
			"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}},
		}
	}
	jsonOK := map[string]any{"200": jsonObj("OK")}

	spec := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":       "FileGate folder API",
			"version":     "1.0.0",
			"description": "Read, edit and write files in one served folder. The master token is part of every path.",
		},
		"servers":  []map[string]any{{"url": base, "description": "This running FileGate instance (token included)"}},
		"security": []map[string]any{{"bearerAuth": []any{}}},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"},
				"apiKeyAuth": map[string]any{"type": "apiKey", "in": "header", "name": "X-Api-Key"},
			},
		},
		"paths": map[string]any{
			"/files/{path}": map[string]any{
				"get":        fileGet,
				"parameters": []map[string]any{{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}}},
				"put": map[string]any{
					"summary":     "Replace a file (atomic)",
					"parameters":  editParams,
					"requestBody": writeBody,
					"responses": map[string]any{
						"200": map[string]any{"description": "Replaced"},
						"201": map[string]any{"description": "Created"},
						"412": jsonObj("ETag mismatch, re-read and retry"),
						"416": jsonObj("Offset outside file"),
					},
				},
				"post": map[string]any{
					"summary":     "append, insert at offset, or overwrite a byte range",
					"parameters":  editParams,
					"requestBody": writeBody,
					"responses": map[string]any{
						"200": map[string]any{"description": "Edited"},
						"201": map[string]any{"description": "Created"},
						"412": jsonObj("ETag mismatch, re-read and retry"),
					},
				},
				"delete": map[string]any{
					"parameters": []map[string]any{
						{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
						{"name": "recursive", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"0", "1"}}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Deleted"}, "404": jsonObj("Not found"), "409": jsonObj("Folder not empty")},
				},
			},
			"/ls/{path}": map[string]any{
				"get": map[string]any{
					"summary": "List a folder",
					"parameters": []map[string]any{
						{"name": "path", "in": "path", "required": false, "schema": map[string]any{"type": "string"}},
						{"name": "depth", "in": "query", "schema": map[string]any{"type": "integer"}},
						{"name": "glob", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Entries"}},
				},
			},
			"/tree/{path}": map[string]any{
				"get": map[string]any{
					"summary": "Recursive tree",
					"parameters": []map[string]any{
						{"name": "path", "in": "path", "required": false, "schema": map[string]any{"type": "string"}},
						{"name": "depth", "in": "query", "schema": map[string]any{"type": "integer"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Tree"}},
				},
			},
			"/stat/{path}": map[string]any{
				"get": map[string]any{
					"summary": "Metadata and ETag",
					"parameters": []map[string]any{
						{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Metadata"}},
				},
			},
			"/mkdir/{path}": map[string]any{
				"post": map[string]any{
					"summary": "Create a folder",
					"parameters": []map[string]any{
						{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK,
				},
			},
			"/mv": map[string]any{
				"post": map[string]any{
					"summary": "Rename or move",
					"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object", "required": []string{"from", "to"}, "properties": map[string]any{
						"from":      map[string]any{"type": "string"},
						"to":        map[string]any{"type": "string"},
						"overwrite": map[string]any{"type": "boolean"},
					}}}}},
					"responses": jsonOK,
				},
			},
			"/search": map[string]any{
				"get": map[string]any{
					"summary": "Grep the folder",
					"parameters": []map[string]any{
						{"name": "q", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						{"name": "path", "in": "query", "schema": map[string]any{"type": "string"}},
						{"name": "glob", "in": "query", "schema": map[string]any{"type": "string"}},
						{"name": "regex", "in": "query", "schema": map[string]any{"type": "string"}},
						{"name": "ignore_case", "in": "query", "schema": map[string]any{"type": "string"}},
						{"name": "context", "in": "query", "schema": map[string]any{"type": "integer"}},
						{"name": "max", "in": "query", "schema": map[string]any{"type": "integer"}},
						{"name": "mode", "in": "query", "schema": map[string]any{"type": "string", "enum": []string{"content", "files"}}},
						{"name": "ignore", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Matches"}},
				},
			},
			"/audit": map[string]any{
				"get": map[string]any{
					"summary": "Recent activity",
					"parameters": []map[string]any{
						{"name": "n", "in": "query", "schema": map[string]any{"type": "integer"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "Events"}},
				},
			},
			"/tools":  map[string]any{"get": map[string]any{"summary": "Machine-readable tool guide and bot prompt", "responses": jsonOK}},
			"/health": map[string]any{"get": map[string]any{"summary": "Liveness (no auth)", "responses": jsonOK}},
		},
	}
	return spec
}
