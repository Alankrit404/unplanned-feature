package filestore

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// SearchParams controls a search across the served tree.
type SearchParams struct {
	Query       string   // substring, or regex when Regex is true
	Path        string   // subdirectory to search, "" = whole root
	Glob        string   // file name filter, e.g. "*.go"
	Ignore      []string // path fragments to skip, e.g. [".git", "node_modules"]
	Regex       bool
	IgnoreCase  bool
	Mode        string // "content" (default) or "files"
	MaxResults  int    // default 200, hard cap 20000
	MaxFiles    int    // default 20000, hard cap 500000
	MaxFileSize int64  // default 8 MiB
	Context     int    // lines of context around a match, 0-5
}

// Match is one content hit.
type Match struct {
	Path   string   `json:"path"`
	Line   int      `json:"line"`
	Column int      `json:"column"` // 1-based byte offset within the line
	Byte   int64    `json:"byte_offset"`
	Text   string   `json:"text"`
	Before []string `json:"before,omitempty"`
	After  []string `json:"after,omitempty"`
}

// SearchResult is the response envelope for searches.
type SearchResult struct {
	Query        string   `json:"query"`
	Path         string   `json:"path"`
	Matches      []Match  `json:"matches"`
	Files        []string `json:"files"` // populated in files mode
	FilesScanned int      `json:"files_scanned"`
	FilesSkipped int      `json:"files_skipped"`
	Truncated    bool     `json:"truncated"`
	DurationMS   int64    `json:"duration_ms"`
}

const (
	contextInlineLimit = 4 << 20 // read whole file into memory below this size
	maxLineCapture     = 8 << 20 // skip files with lines longer than this
	maxTextLen         = 4000    // per-line text sent to clients
)

var (
	errStopWalk    = errors.New("stop walk")
	errLineTooLong = errors.New("line too long")
)

// Search walks the tree and returns content or filename matches.
func (s *Store) Search(p SearchParams) (*SearchResult, error) {
	started := time.Now()
	if p.Query == "" {
		return nil, ErrBadRequest
	}
	if p.Mode == "" {
		p.Mode = "content"
	}
	if p.Mode != "content" && p.Mode != "files" {
		return nil, fmt.Errorf("%w: mode must be content or files", ErrBadRequest)
	}
	if p.MaxResults <= 0 {
		p.MaxResults = 200
	}
	if p.MaxResults > 20000 {
		p.MaxResults = 20000
	}
	if p.MaxFiles <= 0 {
		p.MaxFiles = 20000
	}
	if p.MaxFiles > 500000 {
		p.MaxFiles = 500000
	}
	if p.MaxFileSize <= 0 {
		p.MaxFileSize = 8 << 20
	}
	if p.Context < 0 {
		p.Context = 0
	}
	if p.Context > 5 {
		p.Context = 5
	}

	base, err := s.Resolve(p.Path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(base)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if !info.IsDir() {
		return nil, ErrNotDir
	}

	var re *regexp.Regexp
	if p.Regex {
		pattern := p.Query
		if p.IgnoreCase {
			pattern = "(?i)" + pattern
		}
		if re, err = regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("%w: invalid regex: %v", ErrBadRequest, err)
		}
	}

	res := &SearchResult{
		Query:   p.Query,
		Path:    p.Path,
		Matches: []Match{},
	}
	filesScanned, filesSkipped := 0, 0
	truncated := false

	// matchIn reports the byte index of the first hit in text.
	matchIn := func(text []byte) (int, bool) {
		if p.Regex {
			loc := re.FindIndex(text)
			if loc == nil {
				return -1, false
			}
			return loc[0], true
		}
		if p.IgnoreCase {
			idx := strings.Index(strings.ToLower(string(text)), strings.ToLower(p.Query))
			return idx, idx >= 0
		}
		idx := strings.Index(string(text), p.Query)
		return idx, idx >= 0
	}

	collect := func(m Match) bool {
		res.Matches = append(res.Matches, m)
		if len(res.Matches) >= p.MaxResults {
			truncated = true
			return false
		}
		return true
	}

	walkErr := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == base {
				return err
			}
			return nil // unreadable entries are skipped, search continues
		}
		rel, _ := s.Rel(path)
		if d.IsDir() {
			if path == base {
				return nil
			}
			if hasIgnore(rel, p.Ignore) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if hasIgnore(rel, p.Ignore) {
			return nil
		}
		if p.Glob != "" && !matchGlob(p.Glob, d.Name()) {
			return nil
		}
		filesScanned++
		if filesScanned > p.MaxFiles {
			truncated = true
			return fs.SkipAll
		}

		if p.Mode == "files" {
			if idx, ok := matchIn([]byte(d.Name())); ok {
				if !collect(Match{Path: rel, Line: 0, Column: idx + 1, Byte: 0, Text: d.Name()}) {
					return fs.SkipAll
				}
			}
			return nil
		}

		fi, ierr := d.Info()
		if ierr != nil {
			filesSkipped++
			return nil
		}
		if fi.Size() > p.MaxFileSize {
			filesSkipped++
			return nil
		}
		f, oerr := os.Open(path)
		if oerr != nil {
			filesSkipped++
			return nil
		}
		defer f.Close()

		if p.Context > 0 && fi.Size() <= contextInlineLimit {
			data, rerr := io.ReadAll(io.LimitReader(f, contextInlineLimit))
			if rerr != nil || looksBinary(data) {
				filesSkipped++
				return nil
			}
			lines := splitLines(data)
			for i, ln := range lines {
				idx, ok := matchIn([]byte(ln.text))
				if !ok {
					continue
				}
				m := Match{
					Path:   rel,
					Line:   i + 1,
					Column: idx + 1,
					Byte:   ln.start + int64(idx),
					Text:   clipText(ln.text),
				}
				for j := i - p.Context; j < i; j++ {
					if j >= 0 {
						m.Before = append(m.Before, clipText(lines[j].text))
					}
				}
				for j := i + 1; j <= i+p.Context && j < len(lines); j++ {
					m.After = append(m.After, clipText(lines[j].text))
				}
				if !collect(m) {
					return fs.SkipAll
				}
			}
			return nil
		}

		// Large-file streaming path: no context lines.
		head := make([]byte, 8192)
		n, _ := io.ReadFull(f, head)
		if looksBinary(head[:n]) {
			filesSkipped++
			return nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			filesSkipped++
			return nil
		}
		lineNo := 0
		stop := false
		lerr := forEachLine(f, func(line []byte, start int64) bool {
			lineNo++
			idx, ok := matchIn(line)
			if !ok {
				return true
			}
			m := Match{
				Path:   rel,
				Line:   lineNo,
				Column: idx + 1,
				Byte:   start + int64(idx),
				Text:   clipText(string(line)),
			}
			if !collect(m) {
				stop = true
				return false
			}
			return true
		})
		if lerr != nil && lerr != errStopWalk {
			if lerr == errLineTooLong {
				filesSkipped++
				return nil
			}
			filesSkipped++
		}
		if stop {
			return fs.SkipAll
		}
		return nil
	})

	if walkErr != nil && walkErr != fs.SkipAll && walkErr != errStopWalk {
		return nil, walkErr
	}
	res.FilesScanned = filesScanned
	res.FilesSkipped = filesSkipped
	res.Truncated = truncated
	res.DurationMS = time.Since(started).Milliseconds()
	if p.Mode == "files" {
		out := make([]string, 0, len(res.Matches))
		for _, m := range res.Matches {
			out = append(out, m.Path)
		}
		res.Files = out
		res.Matches = []Match{} // always an array, never null
	}
	return res, nil
}

func clipText(s string) string {
	s = strings.TrimRight(s, "\r")
	if len(s) > maxTextLen {
		return s[:maxTextLen] + "…"
	}
	return s
}

func looksBinary(data []byte) bool {
	for _, b := range data {
		if b == 0 {
			return true
		}
	}
	return false
}

type lineRec struct {
	start int64
	text  string
}

func splitLines(data []byte) []lineRec {
	out := make([]lineRec, 0, 64)
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			out = append(out, lineRec{start: int64(start), text: string(data[start:i])})
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, lineRec{start: int64(start), text: string(data[start:])})
	}
	return out
}

// forEachLine calls fn for each line with its absolute byte offset.
func forEachLine(r io.Reader, fn func(line []byte, start int64) bool) error {
	br := bufio.NewReaderSize(r, 1<<16)
	var (
		buf       []byte
		lineStart int64
		pos       int64
	)
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			pos += int64(len(chunk))
			buf = append(buf, chunk...)
		}
		if err == bufio.ErrBufferFull {
			if len(buf) > maxLineCapture {
				return errLineTooLong
			}
			continue
		}
		if err != nil && err != io.EOF {
			return err
		}
		if len(buf) > 0 {
			line := buf
			if n := len(line); n > 0 && line[n-1] == '\n' {
				line = line[:n-1]
			}
			if !fn(line, lineStart) {
				return errStopWalk
			}
		}
		if err == io.EOF {
			return nil
		}
		buf = buf[:0]
		lineStart = pos
	}
}

// hasIgnore reports whether rel matches any ignore fragment as a whole path
// segment, so ".git" skips any directory named .git at any depth.
func hasIgnore(rel string, ignore []string) bool {
	if len(ignore) == 0 {
		return false
	}
	for _, frag := range ignore {
		f := strings.Trim(strings.TrimSpace(frag), "/")
		if f == "" {
			continue
		}
		if rel == f || strings.HasPrefix(rel, f+"/") ||
			strings.HasSuffix(rel, "/"+f) || strings.Contains(rel, "/"+f+"/") {
			return true
		}
	}
	return false
}

// StatSize is a small helper used by the HTTP layer to bound request bodies.
func StatSize(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// EnsureDir makes rel exist as a directory, returning whether it was created.
func (s *Store) EnsureDir(rel string) (bool, error) {
	abs, err := s.Resolve(rel)
	if err != nil {
		return false, err
	}
	if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
		return false, nil
	}
	if err := s.Mkdir(rel, true); err != nil {
		return false, err
	}
	return true, nil
}
