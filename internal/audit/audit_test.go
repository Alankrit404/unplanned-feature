package audit

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLogWritesAndTails(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	for i := 0; i < 5; i++ {
		l.Log(Event{Source: "api", Kind: "read", Path: "f.txt", Status: 200})
	}
	time.Sleep(10 * time.Millisecond)

	events := l.Tail(3)
	if len(events) != 3 {
		t.Fatalf("tail returned %d events, want 3", len(events))
	}
	if events[0].Kind != "read" || events[2].Path != "f.txt" {
		t.Errorf("event = %+v", events[0])
	}
	if events[0].TS.Location() != time.UTC {
		t.Error("timestamps are not stored in UTC")
	}

	// The file itself must contain one JSON object per line.
	data, err := os.ReadFile(filepath.Join(dir, l.Path()[len(filepath.Dir(l.Path()))+1:]))
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for _, b := range data {
		if b == '\n' {
			lines++
		}
	}
	if lines != 5 {
		t.Errorf("audit file has %d lines, want 5", lines)
	}

	// Tail caps and defaults are respected.
	if got := l.Tail(0); len(got) == 0 {
		t.Error("Tail(0) should default to the last 100 events")
	}
}

func TestSubscribersReceiveEvents(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	ch, cancel := l.Subscribe()
	defer cancel()

	l.Log(Event{Source: "external", Kind: "write", Path: "a.txt"})
	select {
	case ev := <-ch:
		if ev.Source != "external" || ev.Kind != "write" {
			t.Errorf("subscriber got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber did not receive the event")
	}

	// A subscriber that never drains must not block the logger.
	stuck, cancelStuck := l.Subscribe()
	defer cancelStuck()
	for i := 0; i < 100; i++ {
		l.Log(Event{Source: "api", Kind: "read", Path: "x"})
	}
	l.Log(Event{Source: "api", Kind: "read", Path: "final"})
	select {
	case <-stuck:
		// fine, it was drained here
	default:
	}
	if len(l.Tail(1)) != 1 {
		t.Error("a stalled subscriber broke the audit trail")
	}
}
