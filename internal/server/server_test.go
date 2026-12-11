package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filegate/internal/audit"
	"filegate/internal/filestore"
)

const testToken = "fg_testToken"

func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("Hello FileGate\nSecond line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := filestore.New(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	logger, err := audit.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Options{Store: st, Audit: logger, Token: testToken, Root: root})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, root
}

func get(t *testing.T, ts *httptest.Server, path string) *http.Response {
	t.Helper()
	resp, err := http.Get(ts.URL + "/" + testToken + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

func decode(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decode: %v", err)
	}
}

func TestAuth(t *testing.T) {
	ts, _ := newTestServer(t)

	// No token.
	resp, err := http.Get(ts.URL + "/files/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: status %d, want 401", resp.StatusCode)
	}

	// Wrong token.
	resp, _ = http.Get(ts.URL + "/fg_wrong/files/hello.txt")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong token: status %d, want 401", resp.StatusCode)
	}

	// Header auth without a token in the path.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/files/hello.txt", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("bearer auth: status %d, want 200", resp.StatusCode)
	}

	// X-Api-Key auth.
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/files/hello.txt", nil)
	req.Header.Set("X-Api-Key", testToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("api key auth: status %d, want 200", resp.StatusCode)
	}
}

func TestReadVariants(t *testing.T) {
	ts, _ := newTestServer(t)

	resp := get(t, ts, "/files/hello.txt")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "Hello FileGate\nSecond line\n" {
		t.Errorf("full read = %q", body)
	}
	if resp.Header.Get("X-File-Size") != "27" {
		t.Errorf("size header = %q, want 27", resp.Header.Get("X-File-Size"))
	}
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	if !strings.HasPrefix(etag, "ct-") {
		t.Errorf("etag = %q", etag)
	}

	resp = get(t, ts, "/files/hello.txt?offset=6&length=5")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "FileG" {
		t.Errorf("partial read = %q", body)
	}
	if resp.Header.Get("Content-Length") != "5" {
		t.Errorf("partial Content-Length = %q", resp.Header.Get("Content-Length"))
	}

	resp = get(t, ts, "/files/hello.txt?offset=1000")
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("offset past eof: status %d, want 416", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodHead, ts.URL+"/"+testToken+"/files/hello.txt", nil)
	resp, _ = http.DefaultClient.Do(req)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if len(body) != 0 {
		t.Errorf("HEAD returned %d bytes", len(body))
	}
}

func TestBinaryViaBase64(t *testing.T) {
	ts, root := newTestServer(t)
	payload := []byte{0, 1, 2, 255, 254, 10, 13}
	if err := os.WriteFile(filepath.Join(root, "bin.dat"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	resp := get(t, ts, "/files/bin.dat?encoding=base64")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	got, err := base64.StdEncoding.DecodeString(string(body))
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if string(got) != string(payload) {
		t.Errorf("binary round trip = %v, want %v", got, payload)
	}
}

func TestWriteFlowWithETag(t *testing.T) {
	ts, root := newTestServer(t)

	// Create with PUT (POST requires an explicit edit op).
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/"+testToken+"/files/new.txt", strings.NewReader("one"))
	resp, _ := http.DefaultClient.Do(req)
	var created struct {
		Path    string `json:"path"`
		ETag    string `json:"etag"`
		Created bool   `json:"created"`
	}
	decode(t, resp, &created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !created.Created {
		t.Errorf("create: status %d created=%v", resp.StatusCode, created.Created)
	}

	// Replace with a stale etag: refused.
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/"+testToken+"/files/new.txt", strings.NewReader("two"))
	req.Header.Set("If-Match", "ct-stale")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("stale write: status %d, want 412", resp.StatusCode)
	}
	if resp.Header.Get("X-Current-Etag") == "" {
		t.Error("412 did not report the current etag")
	}

	// Replace with the etag from the create response: accepted.
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/"+testToken+"/files/new.txt", strings.NewReader("two"))
	req.Header.Set("If-Match", created.ETag)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("conditional write: status %d, want 200", resp.StatusCode)
	}

	// Append, insert and overwrite through the raw form.
	for _, tc := range []struct {
		query, body, want string
	}{
		{"?op=append", "!!", "two!!"},
		{"?op=insert&offset=0", ">", ">two!!"},
		{"?op=overwrite&offset=0&length=1", "AB", "ABtwo!!"},
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/"+testToken+"/files/new.txt"+tc.query, strings.NewReader(tc.body))
		resp, _ = http.DefaultClient.Do(req)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d, want 200", tc.query, resp.StatusCode)
			continue
		}
		got, err := os.ReadFile(filepath.Join(root, "new.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("%s: file = %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestJSONEnvelopeWrite(t *testing.T) {
	ts, root := newTestServer(t)
	resp, _ := http.Post(ts.URL+"/"+testToken+"/files/j.txt", "application/json",
		strings.NewReader(`{"op":"insert","offset":0,"encoding":"base64","data":"SGVsbG8="}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("json write: status %d, want 201", resp.StatusCode)
	}
	got, err := os.ReadFile(filepath.Join(root, "j.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "Hello" {
		t.Errorf("json write = %q, want Hello", got)
	}

	// An unknown op is a 400, not a silent overwrite.
	resp, _ = http.Post(ts.URL+"/"+testToken+"/files/j.txt", "application/json",
		strings.NewReader(`{"op":"launch","data":"x"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown op: status %d, want 400", resp.StatusCode)
	}

	// POST without any op is a 400.
	resp, _ = http.Post(ts.URL+"/"+testToken+"/files/j.txt", "text/plain", strings.NewReader("x"))
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST without op: status %d, want 400", resp.StatusCode)
	}
}

func TestStructureEndpoints(t *testing.T) {
	ts, root := newTestServer(t)

	resp, _ := http.Post(ts.URL+"/"+testToken+"/mkdir/a/b", "", nil)
	var mk struct {
		Path    string `json:"path"`
		Created bool   `json:"created"`
	}
	decode(t, resp, &mk)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !mk.Created {
		t.Errorf("mkdir: status %d created=%v", resp.StatusCode, mk.Created)
	}
	resp, _ = http.Post(ts.URL+"/"+testToken+"/mkdir/a/b", "", nil)
	decode(t, resp, &mk)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || mk.Created {
		t.Errorf("second mkdir: status %d created=%v, want 200/false", resp.StatusCode, mk.Created)
	}
	resp, _ = http.Post(ts.URL+"/"+testToken+"/mkdir/hello.txt", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("mkdir over a file: status %d, want 409", resp.StatusCode)
	}

	resp, _ = http.Post(ts.URL+"/"+testToken+"/mv", "application/json", strings.NewReader(`{"from":"hello.txt","to":"moved.txt"}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("mv: status %d, want 200", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "moved.txt")); err != nil {
		t.Errorf("moved file missing: %v", err)
	}

	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/"+testToken+"/files/a", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("delete non-empty: status %d, want 409", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/"+testToken+"/files/a?recursive=1", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("delete recursive: status %d, want 200", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodDelete, ts.URL+"/"+testToken+"/files?recursive=1", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("delete root: status %d, want 400", resp.StatusCode)
	}
}

func TestSearchEndpoint(t *testing.T) {
	ts, _ := newTestServer(t)
	var res struct {
		Matches []struct {
			Path   string `json:"path"`
			Line   int    `json:"line"`
			Column int    `json:"column"`
			Byte   int64  `json:"byte_offset"`
			Text   string `json:"text"`
		} `json:"matches"`
		Files        []string `json:"files"`
		Truncated    bool     `json:"truncated"`
		FilesScanned int      `json:"files_scanned"`
	}
	resp := get(t, ts, "/search?q=FileGate&context=1")
	decode(t, resp, &res)
	resp.Body.Close()
	if len(res.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(res.Matches))
	}
	if res.Matches[0].Line != 1 || res.Matches[0].Column != 7 {
		t.Errorf("match position = %+v", res.Matches[0])
	}
	if res.Matches[0].Byte != 6 {
		t.Errorf("byte offset = %d, want 6", res.Matches[0].Byte)
	}

	resp = get(t, ts, "/search?q=hello&mode=files")
	decode(t, resp, &res)
	resp.Body.Close()
	if len(res.Files) != 1 || res.Files[0] != "hello.txt" {
		t.Errorf("files mode = %+v", res.Files)
	}
	if res.Matches == nil {
		t.Error("matches must always be an array")
	}

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/"+testToken+"/search?q="+"(", nil)
	req.URL.RawQuery = "q=%28unclosed&regex=1"
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad regex: status %d, want 400", resp.StatusCode)
	}
}

func TestDocsEndpoints(t *testing.T) {
	ts, _ := newTestServer(t)

	var tools map[string]any
	resp := get(t, ts, "/tools")
	decode(t, resp, &tools)
	resp.Body.Close()
	base, _ := tools["base_url"].(string)
	if !strings.HasSuffix(base, "/"+testToken) {
		t.Errorf("tools base_url = %q", base)
	}
	if _, ok := tools["system_prompt"].(string); !ok {
		t.Error("tools has no system_prompt")
	}

	var spec map[string]any
	resp = get(t, ts, "/openapi.json")
	decode(t, resp, &spec)
	resp.Body.Close()
	if spec["openapi"] != "3.0.3" {
		t.Errorf("openapi version = %v", spec["openapi"])
	}
	servers, _ := spec["servers"].([]any)
	if len(servers) != 1 {
		t.Fatalf("servers = %v", servers)
	}
	first, _ := servers[0].(map[string]any)
	if url, _ := first["url"].(string); !strings.HasSuffix(url, "/"+testToken) {
		t.Errorf("openapi server url = %q", url)
	}
}

func TestAuditRecordsRequests(t *testing.T) {
	ts, _ := newTestServer(t)
	resp := get(t, ts, "/files/hello.txt")
	resp.Body.Close()

	resp = get(t, ts, "/audit?n=10")
	var out struct {
		Events []audit.Event `json:"events"`
	}
	decode(t, resp, &out)
	resp.Body.Close()
	var sawRead bool
	for _, e := range out.Events {
		if e.Source == "api" && e.Kind == "read" && e.Path == "hello.txt" {
			sawRead = true
			if e.Status != http.StatusOK {
				t.Errorf("logged status = %d", e.Status)
			}
		}
	}
	if !sawRead {
		t.Errorf("audit did not record the read: %+v", out.Events)
	}
}

func TestMaxUploadRejectsOversizedBody(t *testing.T) {
	root := t.TempDir()
	st, err := filestore.New(root, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	logger, err := audit.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(New(Options{Store: st, Audit: logger, Token: testToken, Root: root, MaxBody: 64}))
	defer ts.Close()

	// A body larger than the cap must be refused, and must not leave a file.
	big := strings.Repeat("x", 200)
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/"+testToken+"/files/big.txt", strings.NewReader(big))
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized upload: status %d, want 413", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "big.txt")); !os.IsNotExist(err) {
		t.Errorf("oversized upload left a file behind (err=%v)", err)
	}
}
