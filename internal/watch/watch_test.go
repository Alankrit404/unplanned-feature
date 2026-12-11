package watch

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// waitFor waits until done() is true or the deadline passes.
func waitFor(done func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if done() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return done()
}

func TestWatcherReportsExternalChanges(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	out := make(chan Change, 64)
	w, err := New(root, out)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()

	// Give the recursive watches a moment to be installed.
	time.Sleep(100 * time.Millisecond)

	target := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(target, []byte("written by another program\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if !waitFor(func() bool { return len(out) > 0 }, 3*time.Second) {
		t.Fatalf("no event delivered for a new file in %s (watched=%d)", root, len(w.watched))
	}
	ev := <-out
	if ev.Rel != "outside.txt" {
		t.Errorf("rel = %q, want outside.txt", ev.Rel)
	}
	if ev.Path != target {
		t.Errorf("path = %q, want %q", ev.Path, target)
	}
	if ev.Op != "create" && ev.Op != "write" {
		t.Errorf("op = %q, want create or write", ev.Op)
	}

	// A file in a subdirectory must be caught too.
	if err := os.WriteFile(filepath.Join(sub, "deep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool {
		for len(out) > 0 {
			if (<-out).Rel == "sub/deep.txt" {
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Error("no event for a file in a subdirectory")
	}
}

func TestWatcherSuppressesAPITouches(t *testing.T) {
	root := t.TempDir()
	out := make(chan Change, 64)
	w, err := New(root, out)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	time.Sleep(100 * time.Millisecond)

	target := filepath.Join(root, "api.txt")
	if err := os.WriteFile(target, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Drain the initial create event.
	time.Sleep(300 * time.Millisecond)
	for len(out) > 0 {
		<-out
	}

	w.Suppress(target, 2*time.Second)
	if err := os.WriteFile(target, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if len(out) != 0 {
		t.Errorf("suppressed path produced %d events", len(out))
	}

	// After the suppression window, changes are reported again.
	time.Sleep(2 * time.Second)
	if err := os.WriteFile(target, []byte("third"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool { return len(out) > 0 }, 3*time.Second) {
		t.Error("events after the suppression window were not reported")
	}
}

func TestWatcherRecoversAfterRootIsRecreated(t *testing.T) {
	root := t.TempDir()
	out := make(chan Change, 64)
	w, err := New(root, out)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	time.Sleep(100 * time.Millisecond)

	// Deleting the folder makes the kernel drop every watch inside it.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	for len(out) > 0 {
		<-out
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Nothing can see the recreated folder until the rescan re-adds the watch.
	if !waitFor(func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.watched[root]
	}, 4*rescanInterval) {
		t.Fatal("rescan did not re-add the watch on the recreated root")
	}

	if err := os.WriteFile(filepath.Join(root, "again.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool {
		for len(out) > 0 {
			if (<-out).Rel == "again.txt" {
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Error("watcher did not report changes after recovering")
	}
}

func TestWatcherFollowsNewDirectories(t *testing.T) {
	root := t.TempDir()
	out := make(chan Change, 64)
	w, err := New(root, out)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	time.Sleep(100 * time.Millisecond)

	fresh := filepath.Join(root, "brand", "new")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(fresh, "inside.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitFor(func() bool {
		for len(out) > 0 {
			if (<-out).Rel == filepath.ToSlash("brand/new/inside.txt") {
				return true
			}
		}
		return false
	}, 3*time.Second) {
		t.Error("a directory created after startup was not watched")
	}
}
