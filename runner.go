package main

import (
	"context"
	"fmt"
	"os"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"filegate/internal/audit"
	"filegate/internal/tunnel"
	"filegate/internal/ui"
)

// runTUI shows the live dashboard and returns when the user quits.
func runTUI(ctx context.Context, opts ui.Options) error {
	model := ui.New(opts)
	program := tea.NewProgram(model, tea.WithAltScreen())
	go func() {
		<-ctx.Done() // SIGINT/SIGTERM: close the UI, then shut down in run()
		program.Send(tea.QuitMsg{})
	}()
	_, err := program.Run()
	return err
}

// headlessRunner prints the startup banner and then streams one line per
// event. It is what --headless provides for scripts and systemd units.
type headlessRunner struct {
	banner    string
	auditCh   <-chan audit.Event
	tunnelCh  <-chan tunnel.Status
	quiet     bool
	tunnelOff bool
}

func runHeadless(ctx context.Context, h headlessRunner) error {
	if !h.quiet {
		writeBanner(os.Stderr, h.banner)
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-h.auditCh:
			fmt.Fprintln(os.Stdout, formatHeadlessEvent(ev))
		case st := <-h.tunnelCh:
			if !h.quiet {
				fmt.Fprintf(os.Stderr, "tunnel %s %s\n", st.State, st.URL)
			}
		case <-ticker.C:
			// Keeps the loop honest if a channel is closed.
			select {
			case <-ctx.Done():
				return nil
			default:
			}
		}
	}
}

func formatHeadlessEvent(e audit.Event) string {
	line := fmt.Sprintf("%s %-8s %-6s %-30s %4d %8d %4dms",
		e.TS.Local().Format("15:04:05"),
		e.Source, e.Kind, truncate(e.Path, 30),
		e.Status, e.Bytes, e.DurMS)
	if e.Detail != "" {
		line += "  " + e.Detail
	}
	return line
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}
