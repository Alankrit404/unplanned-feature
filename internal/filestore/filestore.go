// Package filestore implements every filesystem operation exposed by the API.
//
// All operations resolve a relative request path against the served root and
// refuse anything that resolves outside it. Writes are serialized per target
// path so concurrent edits from a bot can never interleave and corrupt a file.
package filestore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Sentinel errors mapped to HTTP status codes by the server layer.
var (
	ErrNotFound   = errors.New("not found")
	ErrExists     = errors.New("already exists")
	ErrIsDir      = errors.New("path is a directory")
	ErrNotDir     = errors.New("not a directory")
	ErrNotEmpty   = errors.New("directory is not empty")
	ErrBadOffset  = errors.New("offset outside file")
	ErrOutside    = errors.New("path escapes served root")
	ErrBadRequest = errors.New("bad request")
)

// Store is a rooted view over a directory tree.
type Store struct {
	root      string
	hashLimit int64
	mu        sync.Mutex
	locks     map[string]*sync.Mutex
}

// New validates root and returns a Store.
func New(root string, hashLimit int64) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("root is not a directory: %s", abs)
	}
	if hashLimit <= 0 {
		hashLimit = 16 << 20
	}
	return &Store{root: abs, hashLimit: hashLimit, locks: map[string]*sync.Mutex{}}, nil
}

// Root returns the absolute path being served.
func (s *Store) Root() string { return s.root }

// Rel converts an absolute path back into a request-relative slash path.
// It reports ok=false when abs is outside the root.
func (s *Store) Rel(abs string) (string, bool) {
	rel, err := filepath.Rel(s.root, abs)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if rel == "." {
		return "", true
	}
	return filepath.ToSlash(rel), true
}

// Resolve maps a slash-separated relative path to an absolute path inside root.
// An empty or "/" input resolves to the root itself. ".." components can never
// escape the root.
func (s *Store) Resolve(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return s.root, nil
	}
	if strings.ContainsRune(rel, 0) {
		return "", ErrBadRequest
	}
	// Treat the input as rooted so any .. is collapsed by Clean, then verify
	// the joined result really is inside the root.
	clean := filepath.Clean("/" + filepath.FromSlash(rel))
	abs := filepath.Join(s.root, clean)
	if abs != s.root && !strings.HasPrefix(abs, s.root+string(filepath.Separator)) {
		return "", ErrOutside
	}
	return abs, nil
}

// Meta is the metadata envelope returned to clients.
type Meta struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Dir   bool      `json:"dir"`
	Mode  string    `json:"mode"`
	MTime time.Time `json:"mtime"`
	ETag  string    `json:"etag"`
}

// Stat returns metadata for a path. Symlinks are followed.
func (s *Store) Stat(rel string) (*Meta, error) {
	abs, err := s.Resolve(rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return s.metaFor(abs, rel, info), nil
}

func (s *Store) metaFor(abs, rel string, info os.FileInfo) *Meta {
	return &Meta{
		Path:  rel,
		Size:  info.Size(),
		Dir:   info.IsDir(),
		Mode:  info.Mode().String(),
		MTime: info.ModTime(),
		ETag:  s.ETag(abs, info),
	}
}

// ETag computes a content hash for files up to hashLimit, falling back to a
// size+mtime tag for larger files so reads stay cheap.
func (s *Store) ETag(abs string, info os.FileInfo) string {
	if info.IsDir() || info.Size() > s.hashLimit {
		return fmt.Sprintf("st-%x-%d", info.ModTime().UnixNano(), info.Size())
	}
	f, err := os.Open(abs)
	if err != nil {
		return fmt.Sprintf("st-%x-%d", info.ModTime().UnixNano(), info.Size())
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Sprintf("st-%x-%d", info.ModTime().UnixNano(), info.Size())
	}
	return "ct-" + hex.EncodeToString(h.Sum(nil))[:20]
}

// Open opens a file for reading and returns its metadata.
func (s *Store) Open(rel string) (*os.File, *Meta, error) {
	abs, err := s.Resolve(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, nil, wrapNotFound(err)
	}
	if info.IsDir() {
		return nil, nil, ErrIsDir
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, nil, wrapNotFound(err)
	}
	return f, s.metaFor(abs, rel, info), nil
}

// Entry is a single directory entry in API responses.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"` // file | dir | symlink | other
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	MTime   time.Time `json:"mtime"`
	ETag    string    `json:"etag,omitempty"`
	Entries int       `json:"entries,omitempty"` // dirs: direct child count
}

func entryType(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "symlink"
	case mode&os.ModeDir != 0:
		return "dir"
	case mode.IsRegular():
		return "file"
	default:
		return "other"
	}
}

// ListOptions controls directory listing.
type ListOptions struct {
	Depth int    // 0 = immediate children only, N = N more levels
	Glob  string // match entry names at the requested level, "" = all
}

// List returns the entries under rel.
func (s *Store) List(rel string, opts ListOptions) ([]Entry, error) {
	abs, err := s.Resolve(rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if !info.IsDir() {
		return nil, ErrNotDir
	}
	if opts.Depth < 0 {
		opts.Depth = 0
	}
	if opts.Depth > 16 {
		opts.Depth = 16
	}
	out := []Entry{}
	if err := s.walkEntries(abs, rel, opts.Depth, 0, opts.Glob, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// walkEntries collects entries under abs. glob, when set, filters entry names
// at every level so "ls?depth=3&glob=*.md" lists every markdown file in the
// tree, while directories are still descended into.
func (s *Store) walkEntries(abs, rel string, maxDepth, depth int, glob string, out *[]Entry) error {
	des, err := os.ReadDir(abs)
	if err != nil {
		return err
	}
	type item struct {
		e  os.DirEntry
		fi os.FileInfo
	}
	items := make([]item, 0, len(des))
	for _, de := range des {
		fi, ierr := de.Info()
		if ierr != nil {
			continue
		}
		items = append(items, item{de, fi})
	}
	sort.Slice(items, func(i, j int) bool {
		di, dj := items[i].fi.IsDir(), items[j].fi.IsDir()
		if di != dj {
			return di
		}
		return items[i].e.Name() < items[j].e.Name()
	})
	for _, it := range items {
		name := it.e.Name()
		childRel := join(rel, name)
		childAbs := filepath.Join(abs, name)
		fi := it.fi
		matches := glob == "" || matchGlob(glob, name)
		if fi.Mode()&os.ModeSymlink != 0 {
			// Report symlinks as such without following, so trees cannot loop.
			e := Entry{Name: name, Path: childRel, Type: "symlink", Size: fi.Size(), Mode: fi.Mode().String(), MTime: fi.ModTime()}
			if ti, terr := os.Stat(childAbs); terr == nil {
				e.Size = ti.Size()
			}
			if matches {
				*out = append(*out, e)
			}
			continue
		}
		if fi.IsDir() {
			if matches {
				e := Entry{Name: name, Path: childRel, Type: "dir", Size: fi.Size(), Mode: fi.Mode().String(), MTime: fi.ModTime()}
				if sub, serr := os.ReadDir(childAbs); serr == nil {
					e.Entries = len(sub)
				}
				*out = append(*out, e)
			}
			if depth < maxDepth {
				_ = s.walkEntries(childAbs, childRel, maxDepth, depth+1, glob, out)
			}
			continue
		}
		if !matches {
			continue
		}
		e := Entry{Name: name, Path: childRel, Type: entryType(fi.Mode()), Size: fi.Size(), Mode: fi.Mode().String(), MTime: fi.ModTime()}
		if e.Type == "file" {
			e.ETag = s.ETag(childAbs, fi)
		}
		*out = append(*out, e)
	}
	return nil
}

func matchGlob(pattern, name string) bool {
	ok, err := filepath.Match(pattern, name)
	return err == nil && ok
}

// Node is a node in a recursive tree response.
type Node struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	Type     string    `json:"type"`
	Size     int64     `json:"size"`
	MTime    time.Time `json:"mtime"`
	Children []Node    `json:"children,omitempty"`
}

// Tree returns a recursive listing up to depth levels below rel.
func (s *Store) Tree(rel string, depth int) (*Node, error) {
	abs, err := s.Resolve(rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if depth < 0 {
		depth = 0
	}
	if depth > 32 {
		depth = 32
	}
	return s.treeInto(abs, rel, info.Name(), info, 0, depth)
}

func (s *Store) treeInto(abs, rel, name string, info os.FileInfo, depth, max int) (*Node, error) {
	n := &Node{Name: name, Path: rel, Type: entryType(info.Mode()), Size: info.Size(), MTime: info.ModTime()}
	if !info.IsDir() || depth >= max {
		return n, nil
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return n, nil
	}
	type treeItem struct {
		base string
		fi   os.FileInfo
		dir  bool
	}
	items := make([]treeItem, 0, len(des))
	for _, de := range des {
		fi, ierr := de.Info()
		if ierr != nil {
			continue
		}
		items = append(items, treeItem{base: de.Name(), fi: fi, dir: fi.IsDir()})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].dir != items[j].dir {
			return items[i].dir
		}
		return items[i].base < items[j].base
	})
	for _, it := range items {
		if it.fi.Mode()&os.ModeSymlink != 0 {
			n.Children = append(n.Children, Node{Name: it.base, Path: join(rel, it.base), Type: "symlink", Size: it.fi.Size(), MTime: it.fi.ModTime()})
			continue
		}
		child, err := s.treeInto(filepath.Join(abs, it.base), join(rel, it.base), it.base, it.fi, depth+1, max)
		if err != nil {
			continue
		}
		n.Children = append(n.Children, *child)
	}
	return n, nil
}

func join(rel, name string) string {
	if rel == "" {
		return name
	}
	return rel + "/" + name
}

// Mkdir creates a directory. parents=false requires the parent to exist.
func (s *Store) Mkdir(rel string, parents bool) error {
	abs, err := s.Resolve(rel)
	if err != nil {
		return err
	}
	if abs == s.root {
		return ErrExists
	}
	if parents {
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return translateErr(err)
		}
		return nil
	}
	if err := os.Mkdir(abs, 0o755); err != nil {
		return translateErr(err)
	}
	return nil
}

// Remove deletes a file or directory. recursive is required for directories
// that still contain entries.
func (s *Store) Remove(rel string, recursive bool) error {
	abs, err := s.Resolve(rel)
	if err != nil {
		return err
	}
	if abs == s.root {
		return fmt.Errorf("%w: refusing to delete the served root", ErrBadRequest)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return wrapNotFound(err)
	}
	if info.IsDir() && !recursive {
		des, rerr := os.ReadDir(abs)
		if rerr != nil {
			return rerr
		}
		if len(des) > 0 {
			return ErrNotEmpty
		}
	}
	if err := os.RemoveAll(abs); err != nil {
		return translateErr(err)
	}
	return nil
}

// MoveResult reports a completed move.
type MoveResult struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Move renames or moves a path. overwrite allows replacing the destination.
// Cross-filesystem moves fall back to copy + delete.
func (s *Store) Move(fromRel, toRel string, overwrite bool) (*MoveResult, error) {
	fromAbs, err := s.Resolve(fromRel)
	if err != nil {
		return nil, err
	}
	toAbs, err := s.Resolve(toRel)
	if err != nil {
		return nil, err
	}
	if fromAbs == toAbs {
		return nil, fmt.Errorf("%w: source and destination are identical", ErrBadRequest)
	}
	if fromAbs == s.root || toAbs == s.root {
		return nil, fmt.Errorf("%w: cannot move the served root", ErrBadRequest)
	}
	if _, err := os.Lstat(fromAbs); err != nil {
		return nil, wrapNotFound(err)
	}
	if _, err := os.Lstat(toAbs); err == nil && !overwrite {
		return nil, ErrExists
	}
	unlock := s.lockBoth(fromAbs, toAbs)
	defer unlock()
	if err := os.Rename(fromAbs, toAbs); err != nil {
		if !isCrossDevice(err) {
			return nil, translateErr(err)
		}
		if err := copyTree(fromAbs, toAbs); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(fromAbs); err != nil {
			return nil, err
		}
	}
	fromOut, _ := s.Rel(fromAbs)
	toOut, _ := s.Rel(toAbs)
	return &MoveResult{From: fromOut, To: toOut}, nil
}

// lockFor returns an unlock function for the write lock of abs.
func (s *Store) lockFor(abs string) func() {
	s.mu.Lock()
	l, ok := s.locks[abs]
	if !ok {
		l = &sync.Mutex{}
		s.locks[abs] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *Store) lockBoth(a, b string) func() {
	first, second := a, b
	if second < first {
		first, second = b, a
	}
	s.mu.Lock()
	l1, ok := s.locks[first]
	if !ok {
		l1 = &sync.Mutex{}
		s.locks[first] = l1
	}
	l2, ok := s.locks[second]
	if !ok {
		l2 = &sync.Mutex{}
		s.locks[second] = l2
	}
	s.mu.Unlock()
	l1.Lock()
	l2.Lock()
	return func() {
		l2.Unlock()
		l1.Unlock()
	}
}

// wrapNotFound normalizes os errors into sentinels where possible.
func wrapNotFound(err error) error {
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return ErrNotFound
	}
	return err
}

func translateErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case os.IsExist(err):
		return ErrExists
	case os.IsNotExist(err):
		return ErrNotFound
	case os.IsPermission(err):
		return err
	}
	if strings.Contains(strings.ToLower(err.Error()), "not a directory") {
		return ErrNotDir
	}
	if strings.Contains(strings.ToLower(err.Error()), "is a directory") {
		return ErrIsDir
	}
	return err
}

func isCrossDevice(err error) bool {
	var le *os.LinkError
	if errors.As(err, &le) && le.Err != nil {
		err = le.Err
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "cross-device") || strings.Contains(s, "invalid cross-device link")
}

// copyTree copies a file or directory tree from src to dst.
func copyTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
			return err
		}
		des, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, de := range des {
			if err := copyTree(filepath.Join(src, de.Name()), filepath.Join(dst, de.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		_ = os.Remove(dst)
		return os.Symlink(target, dst)
	}
	return copyFile(src, dst, info.Mode())
}

// copyFile streams src to dst preserving mode.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
