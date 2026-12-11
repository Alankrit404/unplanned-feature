package filestore

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// WriteOp identifies an edit operation.
type WriteOp string

const (
	OpPut       WriteOp = "put"       // replace whole file
	OpAppend    WriteOp = "append"    // add at end of file
	OpInsert    WriteOp = "insert"    // insert at offset, shifting the tail right
	OpOverwrite WriteOp = "overwrite" // replace [offset, offset+length) with the body
)

// WriteRequest describes a single edit against a path.
type WriteRequest struct {
	Op      WriteOp
	Offset  int64       // used by insert/overwrite
	Length  int64       // overwrite: bytes replaced; -1 means "through end of file"
	Parents bool        // create missing parent directories
	IfMatch string      // "" = no precondition, "*" = file must exist, else ETag
	Mode    os.FileMode // explicit mode for created files
	HasMode bool        // Mode was set explicitly
	Reader  io.Reader   // new content
}

// ETagMismatchError is returned when a conditional write is stale.
type ETagMismatchError struct {
	Current string
}

func (e *ETagMismatchError) Error() string {
	return fmt.Sprintf("etag mismatch: current %s", e.Current)
}

// WriteResult describes the outcome of a write.
type WriteResult struct {
	Path         string `json:"path"`
	Size         int64  `json:"size"`
	ETag         string `json:"etag"`
	MTime        string `json:"mtime"`
	Created      bool   `json:"created"`
	BytesWritten int64  `json:"bytes_written"`
	Op           string `json:"op"`
}

// Write applies a single edit atomically (except append, which is documented
// as non-atomic and uses O_APPEND).
func (s *Store) Write(rel string, req WriteRequest) (*WriteResult, error) {
	if req.Reader == nil {
		req.Reader = strings.NewReader("")
	}
	if req.Op == "" {
		req.Op = OpPut
	}
	if req.Length == 0 && req.Op == OpOverwrite {
		req.Length = -1 // overwrite with no length replaces the tail
	}
	abs, err := s.Resolve(rel)
	if err != nil {
		return nil, err
	}
	if abs == s.root {
		return nil, fmt.Errorf("%w: cannot write the served root itself", ErrBadRequest)
	}

	unlock := s.lockFor(abs)
	defer unlock()

	info, statErr := os.Stat(abs)
	if statErr == nil && info.IsDir() {
		return nil, ErrIsDir
	}
	exists := statErr == nil

	// Conditional write: if_match must match the current ETag.
	if req.IfMatch != "" {
		if !exists {
			return nil, &ETagMismatchError{Current: ""}
		}
		if !etagMatches(req.IfMatch, s.ETag(abs, info)) {
			return nil, &ETagMismatchError{Current: s.ETag(abs, info)}
		}
	}

	mode := os.FileMode(0o644)
	if exists {
		mode = info.Mode().Perm()
	}
	if req.HasMode {
		mode = req.Mode
	}

	if !exists && !req.Parents {
		parent := filepath.Dir(abs)
		if pi, perr := os.Stat(parent); perr != nil || !pi.IsDir() {
			return nil, fmt.Errorf("%w: parent directory does not exist (pass parents=1 to create it)", ErrBadRequest)
		}
	} else if !exists && req.Parents {
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, translateErr(err)
		}
	}

	var written int64
	switch req.Op {
	case OpPut:
		written, err = atomicReplace(abs, req.Reader, mode)
	case OpAppend:
		written, err = appendTo(abs, req.Reader, mode)
	case OpInsert:
		if req.Offset < 0 {
			req.Offset = 0
		}
		written, err = spliceRange(abs, req.Offset, req.Reader, 0, mode, exists, info)
	case OpOverwrite:
		if req.Offset < 0 {
			req.Offset = 0
		}
		if req.Length < 0 {
			req.Length = -1
		}
		written, err = spliceRange(abs, req.Offset, req.Reader, req.Length, mode, exists, info)
	default:
		return nil, fmt.Errorf("%w: unknown op %q (put|append|insert|overwrite)", ErrBadRequest, req.Op)
	}
	if err != nil {
		return nil, err
	}

	newInfo, nerr := os.Stat(abs)
	if nerr != nil {
		return nil, nerr
	}
	return &WriteResult{
		Path:         rel,
		Size:         newInfo.Size(),
		ETag:         s.ETag(abs, newInfo),
		MTime:        newInfo.ModTime().UTC().Format(time.RFC3339Nano),
		Created:      !exists,
		BytesWritten: written,
		Op:           string(req.Op),
	}, nil
}

// etagMatches compares a client-supplied If-Match value (which may be a
// comma-separated list, and may be quoted) against the current ETag.
func etagMatches(header, current string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.Trim(strings.TrimSpace(part), `"`)
		p = strings.TrimPrefix(p, "W/")
		p = strings.Trim(p, `"`)
		if p == "*" {
			return true
		}
		if p == current {
			return true
		}
	}
	return false
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// atomicReplace streams the body into a sibling temp file, fsyncs it, and
// renames it over the target. Readers never observe a partial file.
func atomicReplace(abs string, r io.Reader, mode os.FileMode) (int64, error) {
	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(abs)+".fg-tmp-")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func(e error) (int64, error) {
		tmp.Close()
		os.Remove(tmpName)
		return 0, e
	}
	cw := &countingWriter{w: tmp}
	if _, err := io.Copy(cw, r); err != nil {
		return cleanup(err)
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		return cleanup(err)
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		os.Remove(tmpName)
		return 0, translateErr(err)
	}
	return cw.n, nil
}

// appendTo appends via O_APPEND. If the reader fails part way through (for
// example an oversized upload), the partial append is rolled back so the file
// is never left half-appended.
func appendTo(abs string, r io.Reader, mode os.FileMode) (int64, error) {
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_APPEND, mode.Perm())
	if err != nil {
		return 0, translateErr(err)
	}
	origSize, serr := f.Seek(0, io.SeekEnd)
	if serr != nil {
		f.Close()
		return 0, serr
	}
	cw := &countingWriter{w: f}
	if _, err := io.Copy(cw, r); err != nil {
		_ = f.Truncate(origSize)
		f.Close()
		return 0, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return cw.n, nil
}

// spliceRange writes the body at offset while streaming the untouched parts of
// the original file around it. replaceLen == 0 inserts; replaceLen > 0 replaces
// that many bytes; replaceLen == -1 replaces everything from offset to EOF.
// The result is always swapped in atomically.
func spliceRange(abs string, offset int64, r io.Reader, replaceLen int64, mode os.FileMode, exists bool, info os.FileInfo) (int64, error) {
	var size int64
	if exists {
		size = info.Size()
	}
	if offset > size {
		return 0, ErrBadOffset
	}
	if replaceLen > 0 && offset+replaceLen > size {
		return 0, ErrBadOffset
	}

	dir := filepath.Dir(abs)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(abs)+".fg-tmp-")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func(e error) (int64, error) {
		tmp.Close()
		os.Remove(tmpName)
		return 0, e
	}

	var src *os.File
	if exists {
		src, err = os.Open(abs)
		if err != nil {
			return cleanup(translateErr(err))
		}
		defer src.Close()
	}

	// Head: bytes [0, offset).
	if src != nil && offset > 0 {
		if _, err := io.CopyN(tmp, src, offset); err != nil {
			return cleanup(err)
		}
	}
	// Body: the new content.
	cw := &countingWriter{w: tmp}
	if _, err := io.Copy(cw, r); err != nil {
		return cleanup(err)
	}
	// Tail: bytes after the replaced range.
	if src != nil {
		var tailStart int64
		switch {
		case replaceLen == 0:
			tailStart = offset // insert: nothing consumed yet
		case replaceLen < 0:
			tailStart = size // replace through EOF: no tail
		default:
			tailStart = offset + replaceLen
		}
		if tailStart < size {
			if _, err := src.Seek(tailStart, io.SeekStart); err != nil {
				return cleanup(err)
			}
			if _, err := io.Copy(tmp, src); err != nil {
				return cleanup(err)
			}
		}
	}
	if err := tmp.Chmod(mode.Perm()); err != nil {
		return cleanup(err)
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		os.Remove(tmpName)
		return 0, translateErr(err)
	}
	return cw.n, nil
}
