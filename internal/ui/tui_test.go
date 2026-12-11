package ui

import (
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"filegate/internal/audit"
	"filegate/internal/tunnel"
)

func testOptions() Options {
	return Options{
		Root:        "/tmp/folder",
		Token:       "fg_testToken",
		LocalURL:    "http://127.0.0.1:7799/fg_testToken",
		TunnelState: "off",
		Started:     time.Now(),
	}
}

// TestModelKeepsAPIEvents guards the pointer-receiver bug that made the UI
// silently drop every request it received.
func TestModelKeepsAPIEvents(t *testing.T) {
	m := New(testOptions())
	next, _ := m.Update(auditMsg(audit.Event{
		Source: "api", Kind: "write", Path: "notes/a.txt", Status: 200, Bytes: 12, DurMS: 4,
	}))
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", next)
	}
	if got.requests != 1 {
		t.Errorf("requests = %d, want 1 (event was dropped)", got.requests)
	}
	if len(got.logs) != 1 {
		t.Fatalf("request log has %d lines, want 1", len(got.logs))
	}
	if got.logs[0].plain == "" {
		t.Error("request log line has no text")
	}
	// The pane must actually be told about it.
	got.RefreshContent()
	if got.logView.TotalLineCount() != 1 {
		t.Errorf("viewport holds %d lines, want 1", got.logView.TotalLineCount())
	}
}

func TestModelRoutesExternalChanges(t *testing.T) {
	m := New(testOptions())
	next, _ := m.Update(auditMsg(audit.Event{Source: "external", Kind: "write", Path: "b.txt"}))
	got := next.(Model)
	if got.extWrites != 1 {
		t.Errorf("external changes = %d, want 1", got.extWrites)
	}
	if len(got.acts) != 1 {
		t.Errorf("activity log has %d lines, want 1", len(got.acts))
	}
	if got.requests != 0 {
		t.Errorf("external change was counted as a request: %d", got.requests)
	}
}

func TestModelKeys(t *testing.T) {
	m := New(testOptions())
	// Give the model a window size, otherwise View reports the startup line.
	sized, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = sized.(Model)

	// r reveals the token.
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	got := next.(Model)
	if !got.reveal {
		t.Error("r did not reveal the token")
	}
	if !contains(got.View(), "fg_testToken") {
		t.Error("revealed view does not contain the token")
	}
	next, _ = got.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	if next.(Model).reveal {
		t.Error("r did not hide the token again")
	}

	// / starts a filter, typing adds to it, Enter ends it.
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	if !next.(Model).filterOn {
		t.Error("/ did not enter filter mode")
	}
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if next.(Model).filter != "a" {
		t.Errorf("filter = %q, want a", next.(Model).filter)
	}
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if next.(Model).filterOn {
		t.Error("Enter did not leave filter mode")
	}
}

func TestModelFiltering(t *testing.T) {
	m := New(testOptions())
	for _, p := range []string{"a.txt", "b.go", "c.txt"} {
		next, _ := m.Update(auditMsg(audit.Event{Source: "api", Kind: "read", Path: p}))
		m = next.(Model)
	}
	m.filter = ".txt"
	shown := m.filterLines(m.logs)
	if len(shown) != 2 {
		t.Errorf("filter .txt kept %d lines, want 2", len(shown))
	}
	m.filter = "nothing-matches"
	if shown := m.filterLines(m.logs); len(shown) != 1 {
		t.Errorf("empty filter result = %d lines, want 1 placeholder", len(shown))
	}
}

func TestModelTunnelStatus(t *testing.T) {
	m := New(testOptions())
	next, _ := m.Update(tunnelMsg(tunnel.Status{State: "online", URL: "https://x.trycloudflare.com"}))
	got := next.(Model)
	if got.tunnelURL != "https://x.trycloudflare.com" {
		t.Errorf("tunnel URL = %q", got.tunnelURL)
	}
	if !contains(got.tunnelLine(), "online") {
		t.Errorf("tunnel line = %q, want it to say online", got.tunnelLine())
	}
}

func TestModelSizeFallback(t *testing.T) {
	m := New(testOptions())
	next, _ := m.Update(sizeFallback{})
	got := next.(Model)
	if got.width == 0 || got.height == 0 {
		t.Error("size fallback did not set a window size")
	}
	if !contains(got.View(), "FileGate") {
		t.Error("view did not render after the size fallback")
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
