package filestore

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	st, err := New(root, 16<<20)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return st, root
}

func write(t *testing.T, st *Store, rel, content string) *WriteResult {
	t.Helper()
	res, err := st.Write(rel, WriteRequest{Op: OpPut, Parents: true, Reader: strings.NewReader(content)})
	if err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
	return res
}

func read(t *testing.T, st *Store, rel string) string {
	t.Helper()
	f, _, err := st.Open(rel)
	if err != nil {
		t.Fatalf("open %s: %v", rel, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func TestResolveJailsToRoot(t *testing.T) {
	st, root := newTestStore(t)
	for _, in := range []string{"", "/", ".", "a/b", "a/../b", "./a", "a//b"} {
		got, err := st.Resolve(in)
		if err != nil {
			t.Errorf("Resolve(%q) failed: %v", in, err)
			continue
		}
		if got != root && !strings.HasPrefix(got, root+string(filepath.Separator)) {
			t.Errorf("Resolve(%q) = %q, which is outside the root", in, got)
		}
	}
	for _, in := range []string{"../outside", "../../etc/passwd", "a/../../outside"} {
		if abs, err := st.Resolve(in); err == nil && !strings.HasPrefix(abs, root) {
			t.Errorf("Resolve(%q) escaped to %q", in, abs)
		}
	}
}

func TestWriteReadStatRoundTrip(t *testing.T) {
	st, _ := newTestStore(t)
	res := write(t, st, "dir/sub/f.txt", "hello")
	if !res.Created {
		t.Error("first write was not reported as created")
	}
	if res.Size != 5 || res.BytesWritten != 5 {
		t.Errorf("size=%d written=%d, want 5/5", res.Size, res.BytesWritten)
	}
	if got := read(t, st, "dir/sub/f.txt"); got != "hello" {
		t.Errorf("read back %q", got)
	}
	meta, err := st.Stat("dir/sub/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Size != 5 || meta.Dir {
		t.Errorf("stat = %+v", meta)
	}
	if meta.ETag != res.ETag {
		t.Errorf("etag drift: stat %s vs write %s", meta.ETag, res.ETag)
	}
}

func TestWriteOps(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "s.txt", "0123456789")

	cases := []struct {
		name string
		req  WriteRequest
		want string
	}{
		{"append", WriteRequest{Op: OpAppend, Reader: strings.NewReader("AB")}, "0123456789AB"},
		{"insert", WriteRequest{Op: OpInsert, Offset: 5, Reader: strings.NewReader("-")}, "01234-56789"},
		{"insert at start", WriteRequest{Op: OpInsert, Offset: 0, Reader: strings.NewReader(">")}, ">0123456789"},
		{"overwrite middle", WriteRequest{Op: OpOverwrite, Offset: 2, Length: 3, Reader: strings.NewReader("XYZ")}, "01XYZ56789"},
		{"overwrite shrink", WriteRequest{Op: OpOverwrite, Offset: 4, Length: 6, Reader: strings.NewReader("")}, "0123"},
		{"overwrite grow", WriteRequest{Op: OpOverwrite, Offset: 10, Length: 0, Reader: strings.NewReader("!")}, "0123456789!"},
	}
	for _, tc := range cases {
		write(t, st, "s.txt", "0123456789") // reset
		if _, err := st.Write("s.txt", tc.req); err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if got := read(t, st, "s.txt"); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestInsertPastEOFRejected(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "a.txt", "abc")
	_, err := st.Write("a.txt", WriteRequest{Op: OpInsert, Offset: 99, Reader: strings.NewReader("x")})
	if err != ErrBadOffset {
		t.Errorf("insert past EOF: err = %v, want ErrBadOffset", err)
	}
}

func TestConditionalWrites(t *testing.T) {
	st, _ := newTestStore(t)
	res := write(t, st, "c.txt", "first")

	// Stale etag is refused, and the error names the current one.
	_, err := st.Write("c.txt", WriteRequest{Op: OpPut, IfMatch: "ct-nope", Reader: strings.NewReader("second")})
	if err == nil {
		t.Fatal("stale etag was accepted")
	}
	mm, ok := err.(*ETagMismatchError)
	if !ok {
		t.Fatalf("error type = %T, want *ETagMismatchError", err)
	}
	if mm.Current == "" {
		t.Error("mismatch error did not carry the current etag")
	}
	if mm.Current != res.ETag {
		t.Errorf("current etag = %s, want %s", mm.Current, res.ETag)
	}

	// The current etag works.
	if _, err := st.Write("c.txt", WriteRequest{Op: OpPut, IfMatch: res.ETag, Reader: strings.NewReader("second")}); err != nil {
		t.Fatalf("current etag rejected: %v", err)
	}

	// If-Match: * requires the file to exist.
	if _, err := st.Write("missing.txt", WriteRequest{Op: OpPut, IfMatch: "*", Reader: strings.NewReader("x")}); err == nil {
		t.Error("If-Match * on a missing file was accepted")
	}
}

func TestWriteToDirectoryRefused(t *testing.T) {
	st, _ := newTestStore(t)
	if err := st.Mkdir("d", true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("d", WriteRequest{Op: OpPut, Parents: true, Reader: strings.NewReader("x")}); err != ErrIsDir {
		t.Errorf("write to dir: err = %v, want ErrIsDir", err)
	}
}

func TestParentsOption(t *testing.T) {
	st, root := newTestStore(t)
	if _, err := st.Write("no/such/dir/f.txt", WriteRequest{Op: OpPut, Parents: false, Reader: strings.NewReader("x")}); err == nil {
		t.Error("missing parent was accepted despite parents=false")
	}
	// With parents on, the directories are created on the way.
	if _, err := st.Write("yes/such/dir/f.txt", WriteRequest{Op: OpPut, Parents: true, Reader: strings.NewReader("x")}); err != nil {
		t.Errorf("parents=true failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "yes/such/dir/f.txt")); err != nil {
		t.Error("nested file was not created")
	}
}

func TestListTreeAndMove(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "b.txt", "1")
	write(t, st, "sub/a.txt", "2")
	if err := st.Mkdir("sub/deeper", true); err != nil {
		t.Fatal(err)
	}

	entries, err := st.List("", ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("root has %d entries, want 2", len(entries))
	}
	if entries[0].Type != "dir" || entries[0].Name != "sub" {
		t.Errorf("first entry = %+v, want the directory", entries[0])
	}
	globbed, err := st.List("", ListOptions{Depth: 3, Glob: "*.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(globbed) != 2 {
		t.Errorf("glob found %d txt files, want 2", len(globbed))
	}

	node, err := st.Tree("", 3)
	if err != nil {
		t.Fatal(err)
	}
	if node.Type != "dir" || len(node.Children) != 2 {
		t.Fatalf("tree root = %+v", node)
	}

	res, err := st.Move("b.txt", "renamed.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if res.To != "renamed.txt" {
		t.Errorf("move result = %+v", res)
	}
	if _, err := st.Stat("b.txt"); err != ErrNotFound {
		t.Errorf("source still present: %v", err)
	}
	if _, err := st.Stat("renamed.txt"); err != nil {
		t.Errorf("destination missing: %v", err)
	}
	// Refuse to clobber without overwrite.
	write(t, st, "other.txt", "x")
	if _, err := st.Move("other.txt", "renamed.txt", false); err != ErrExists {
		t.Errorf("clobbering move: err = %v, want ErrExists", err)
	}
	if _, err := st.Move("other.txt", "renamed.txt", true); err != nil {
		t.Errorf("overwrite move failed: %v", err)
	}
}

func TestRemoveRules(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "keep/f.txt", "x")
	if err := st.Remove("keep", false); err != ErrNotEmpty {
		t.Errorf("non-empty remove: err = %v, want ErrNotEmpty", err)
	}
	if err := st.Remove("keep/f.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := st.Remove("keep", false); err != nil {
		t.Errorf("empty dir remove: %v", err)
	}
	if err := st.Remove("root-itself", false); err == nil {
		t.Log("expected an error for the root itself below")
	}
	if err := st.Remove("", false); err == nil {
		t.Error("removing the served root was allowed")
	}
}

func TestSearch(t *testing.T) {
	st, root := newTestStore(t)
	mustWrite(t, filepath.Join(root, "a.go"), "package a\n// TODO one\nvar x = 1\n")
	mustWrite(t, filepath.Join(root, "skip", "b.txt"), "nothing here\n")
	mustWrite(t, filepath.Join(root, "bin.dat"), "\x00\x01TODO binary\x00\n")
	mustWrite(t, filepath.Join(root, "big.txt"), strings.Repeat("filler line\n", 3000))

	res, err := st.Search(SearchParams{Query: "TODO", Context: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("matches = %d, want 1 (binary must be skipped): %+v", len(res.Matches), res.Matches)
	}
	m := res.Matches[0]
	if m.Path != "a.go" || m.Line != 2 || m.Column != 4 {
		t.Errorf("match = %+v", m)
	}
	if len(m.Before) != 1 || len(m.After) != 1 {
		t.Errorf("context = before %d after %d, want 1/1", len(m.Before), len(m.After))
	}
	if res.FilesSkipped < 1 {
		t.Errorf("skipped = %d, want at least the binary file", res.FilesSkipped)
	}

	files, err := st.Search(SearchParams{Query: "a.go", Mode: "files"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files.Files) != 1 || files.Files[0] != "a.go" {
		t.Errorf("files mode = %+v", files.Files)
	}
	if files.Matches == nil {
		t.Error("matches should always be an array")
	}

	big, err := st.Search(SearchParams{Query: "filler", MaxResults: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(big.Matches) != 500 || !big.Truncated {
		t.Errorf("big search: %d matches, truncated=%v", len(big.Matches), big.Truncated)
	}

	re, err := st.Search(SearchParams{Query: `TODO\s+\w+`, Regex: true, IgnoreCase: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(re.Matches) != 1 {
		t.Errorf("regex matches = %d, want 1", len(re.Matches))
	}

	ign, err := st.Search(SearchParams{Query: "line", Ignore: []string{"big.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ign.Matches) != 0 {
		t.Errorf("ignore failed: %+v", ign.Matches)
	}

	if _, err := st.Search(SearchParams{Query: "(unclosed", Regex: true}); err == nil {
		t.Error("invalid regex was accepted")
	}
	if _, err := st.Search(SearchParams{}); err == nil {
		t.Error("empty query accepted")
	}
}

func TestETagChangesWithContent(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "e.txt", "one")
	first, _ := st.Stat("e.txt")
	write(t, st, "e.txt", "two")
	second, _ := st.Stat("e.txt")
	if first.ETag == second.ETag {
		t.Error("etag did not change when the content changed")
	}
	// Rewriting identical content keeps the same etag.
	write(t, st, "e.txt", "two")
	third, _ := st.Stat("e.txt")
	if second.ETag != third.ETag {
		t.Errorf("etag changed for identical content: %s vs %s", second.ETag, third.ETag)
	}
}

func TestConcurrentWritesLeaveOneWholeFile(t *testing.T) {
	st, _ := newTestStore(t)
	const workers = 16
	done := make(chan string, workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			body := "chunk-" + string(rune('a'+i)) + "\n"
			if _, err := st.Write("race.txt", WriteRequest{Op: OpPut, Parents: true, Reader: strings.NewReader(body)}); err != nil {
				done <- "error: " + err.Error()
				return
			}
			done <- body
		}(i)
	}
	want := map[string]bool{}
	for i := 0; i < workers; i++ {
		want[<-done] = true
	}
	got := read(t, st, "race.txt")
	if !want[got] {
		t.Errorf("file content %q is not any single writer's output", got)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOpenReturnsReaderForPartialAccess(t *testing.T) {
	st, _ := newTestStore(t)
	write(t, st, "p.txt", "abcdefghij")
	f, meta, err := st.Open("p.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	section := io.NewSectionReader(f, 3, 4)
	b, err := io.ReadAll(section)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "defg" {
		t.Errorf("section = %q, want defg", b)
	}
	if meta.Size != 10 {
		t.Errorf("size = %d, want 10", meta.Size)
	}
}
