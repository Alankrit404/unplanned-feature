// Package audit writes an append-only JSONL record of everything that happens
// to the served folder, and fans events out to live subscribers (the TUI).
package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Event is one audit record.
type Event struct {
	TS      time.Time `json:"ts"`
	Source  string    `json:"source"` // api | external | system | tunnel
	Kind    string    `json:"kind"`
	Method  string    `json:"method,omitempty"`
	Path    string    `json:"path,omitempty"`
	AbsPath string    `json:"abs_path,omitempty"`
	Status  int       `json:"status,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
	DurMS   int64     `json:"duration_ms,omitempty"`
	Client  string    `json:"client,omitempty"`
	Detail  string    `json:"detail,omitempty"`
}

// Logger writes events to a JSONL file and notifies subscribers.
type Logger struct {
	mu   sync.Mutex
	f    *os.File
	path string
	subs map[int]chan Event
	next int
}

// New opens (or creates) the audit file for today in dir.
func New(dir string) (*Logger, error) {
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	name := "audit-" + time.Now().Format("2006-01-02") + ".jsonl"
	full := filepath.Join(dir, name)
	f, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Logger{f: f, path: full, subs: map[int]chan Event{}}, nil
}

// Path returns the audit file currently in use.
func (l *Logger) Path() string { return l.path }

// Log records an event. It never blocks and never fails the caller: the audit
// trail must not be able to slow down or break the API.
func (l *Logger) Log(e Event) {
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	if e.TS.Location() != time.UTC {
		e.TS = e.TS.UTC()
	}
	if e.Source == "" {
		e.Source = "system"
	}
	l.mu.Lock()
	line, err := json.Marshal(e)
	if err == nil {
		line = append(line, '\n')
		_, _ = l.f.Write(line)
	}
	subs := make([]chan Event, 0, len(l.subs))
	for _, ch := range l.subs {
		subs = append(subs, ch)
	}
	l.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- e:
		default: // slow subscriber drops the live view; the file keeps it
		}
	}
}

// Subscribe returns a channel of live events plus a cancel function.
func (l *Logger) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 4096)
	l.mu.Lock()
	id := l.next
	l.next++
	l.subs[id] = ch
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, id)
		l.mu.Unlock()
		close(ch)
	}
}

// Tail returns the last n events from the current audit file.
func (l *Logger) Tail(n int) []Event {
	if n <= 0 {
		n = 100
	}
	if n > 5000 {
		n = 5000
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if err != nil {
		return nil
	}
	defer f.Close()

	const chunk = 64 << 10 // 64 KiB
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil || size == 0 {
		return nil
	}
	var (
		buf   []byte
		start = size
		want  = n + 1
	)
	for start > 0 && bytes.Count(buf, []byte{'\n'}) < want {
		read := int64(chunk)
		if read > start {
			read = start
		}
		start -= read
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			break
		}
		block := make([]byte, read)
		if _, err := io.ReadFull(f, block); err != nil {
			break
		}
		buf = append(block, buf...)
	}
	// Drop a possibly truncated leading line.
	if idx := bytes.IndexByte(buf, '\n'); idx >= 0 && idx+1 < len(buf) {
		buf = buf[idx+1:]
	}
	out := []Event{}
	sc := bufio.NewScanner(bytes.NewReader(buf))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err == nil {
			out = append(out, e)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// Close flushes and closes the audit file.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
