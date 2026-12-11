// Package watch reports filesystem changes happening inside the served folder,
// so the UI can show what the bot touched versus what a human or another tool
// changed. Events caused by the API itself are suppressed by the server.
package watch

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Change is one filesystem event.
type Change struct {
	Path string // absolute path
	Rel  string // path relative to the served root
	Op   string // create | write | remove | rename | chmod
	Dir  bool
}

// Watcher watches a tree recursively.
type Watcher struct {
	root    string
	fw      *fsnotify.Watcher
	out     chan<- Change
	mu      sync.Mutex
	suppr   map[string]time.Time // absolute path -> suppress until
	watched map[string]bool
	done    chan struct{}
}

// New starts watching root and sends changes on out.
func New(root string, out chan<- Change) (*Watcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{
		root:    root,
		fw:      fw,
		out:     out,
		suppr:   map[string]time.Time{},
		watched: map[string]bool{},
		done:    make(chan struct{}),
	}
	if err := w.addRecursive(root); err != nil {
		fw.Close()
		return nil, err
	}
	go w.loop()
	return w, nil
}

// Suppress ignores events for abs for the next d, because the API itself
// caused them and they are already recorded as api events.
func (w *Watcher) Suppress(abs string, d time.Duration) {
	w.mu.Lock()
	w.suppr[abs] = time.Now().Add(d)
	w.mu.Unlock()
}

func (w *Watcher) suppressed(abs string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	until, ok := w.suppr[abs]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(w.suppr, abs)
		return false
	}
	return true
}

// addRecursive ensures every existing directory under root is watched and
// drops bookkeeping for directories that no longer exist (the kernel drops
// their watches when they are deleted, so a stale entry would hide a
// directory that was recreated later).
func (w *Watcher) addRecursive(root string) error {
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		seen[path] = true
		w.mu.Lock()
		known := w.watched[path]
		w.mu.Unlock()
		if known {
			return nil
		}
		if err := w.fw.Add(path); err != nil {
			return nil // unwatchable directory is skipped
		}
		w.mu.Lock()
		w.watched[path] = true
		w.mu.Unlock()
		return nil
	})
	w.mu.Lock()
	for p := range w.watched {
		if !seen[p] {
			delete(w.watched, p)
		}
	}
	w.mu.Unlock()
	return err
}

// rescanInterval re-verifies the watch set so that a folder which is deleted
// and recreated (rm -rf project && git clone project) is picked up again
// instead of silently going quiet.
const rescanInterval = 5 * time.Second

// tempFileMarker names the staging files used by atomic writes.
const tempFileMarker = ".fg-tmp-"

func (w *Watcher) loop() {
	var cooldown = map[string]time.Time{}
	var cmu sync.Mutex
	rescan := time.NewTicker(rescanInterval)
	defer rescan.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-rescan.C:
			_ = w.addRecursive(w.root)
		case ev, ok := <-w.fw.Events:
			if !ok {
				return
			}
			if w.suppressed(ev.Name) {
				continue
			}
			// Atomic writes stage content in a sibling ".fg-tmp-" file; that
			// bookkeeping is not a real change to the folder.
			if strings.Contains(filepath.Base(ev.Name), tempFileMarker) {
				continue
			}
			// Coalesce the burst of events a single save produces.
			cmu.Lock()
			if last, seen := cooldown[ev.Name]; seen && time.Since(last) < 150*time.Millisecond {
				cmu.Unlock()
				continue
			}
			cooldown[ev.Name] = time.Now()
			cmu.Unlock()

			if ev.Op&fsnotify.Create != 0 {
				if fi, err := statFresh(ev.Name); err == nil && fi.IsDir() {
					_ = w.addRecursive(ev.Name)
				}
			}
			if ev.Op&fsnotify.Remove != 0 || ev.Op&fsnotify.Rename != 0 {
				w.mu.Lock()
				delete(w.watched, ev.Name)
				w.mu.Unlock()
			}
			rel, _ := filepath.Rel(w.root, ev.Name)
			if rel == "." {
				continue
			}
			ch := Change{
				Path: ev.Name,
				Rel:  filepath.ToSlash(rel),
				Op:   opName(ev.Op),
				Dir:  false,
			}
			if fi, err := statFresh(ev.Name); err == nil {
				ch.Dir = fi.IsDir()
			}
			select {
			case w.out <- ch:
			case <-w.done:
				return
			default:
				// UI is busy; the audit file still records this later
			}
		case <-w.fw.Errors:
			// Watcher errors are non-fatal: keep running.
		}
	}
}

func statFresh(path string) (fs.FileInfo, error) {
	return os.Stat(path)
}

// Close stops the watcher.
func (w *Watcher) Close() error {
	select {
	case <-w.done:
	default:
		close(w.done)
	}
	return w.fw.Close()
}

func opName(op fsnotify.Op) string {
	switch {
	case op&fsnotify.Create != 0:
		return "create"
	case op&fsnotify.Write != 0:
		return "write"
	case op&fsnotify.Remove != 0:
		return "remove"
	case op&fsnotify.Rename != 0:
		return "rename"
	case op&fsnotify.Chmod != 0:
		return "chmod"
	}
	return strings.ToLower(op.String())
}
