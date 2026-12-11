// Package ui renders the live terminal dashboard: the API URLs, every request
// the bot makes, and every change that happens inside the served folder.
package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"filegate/internal/audit"
	"filegate/internal/tunnel"
)

// Messages delivered into the Bubble Tea loop.
type (
	auditMsg     audit.Event
	tunnelMsg    tunnel.Status
	tickMsg      time.Time
	bannerDone   struct{}
	statusMsg    string
	sizeFallback struct{}
	statsMsg     struct {
		files int
		bytes int64
	}
)

// fallbackSize is used when the terminal never reports its size, which happens
// in some pty environments (and would otherwise leave the UI unrendered).
var fallbackSize = struct{ w, h int }{100, 32}

// Options carries everything the dashboard needs to know.
type Options struct {
	Root        string
	Token       string
	LocalURL    string // base URL including token
	TunnelState string
	TunnelURL   string
	TunnelErr   string
	AuditCh     <-chan audit.Event
	TunnelCh    <-chan tunnel.Status
	FileCount   int
	DirSize     int64
	StatsFn     func() (int, int64) // counts files and bytes in the served folder
	OnToggle    func()              // t: start/stop the tunnel
	OnCopy      func(url string)    // c/u: copy a URL to the clipboard
	Started     time.Time
}

type logLine struct {
	plain  string // unfiltered text
	styled string
}

// Model is the Bubble Tea model.
type Model struct {
	opts Options

	width  int
	height int

	logs     []logLine
	acts     []logLine
	logView  viewport.Model
	actView  viewport.Model
	focusLog bool
	dirty    bool
	paused   bool
	filterOn bool
	filter   string

	reveal bool
	banner bool
	status string

	tunnelState string
	tunnelURL   string
	tunnelErr   string

	requests  int
	errors    int
	bytesIn   int64
	bytesOut  int64
	extWrites int
}

const maxLines = 3000

// New builds the initial model.
func New(o Options) Model {
	state := o.TunnelState
	if state == "" {
		state = "off"
	}
	return Model{
		opts:        o,
		logView:     viewport.New(40, 10),
		actView:     viewport.New(40, 10),
		focusLog:    true,
		banner:      true,
		reveal:      false,
		tunnelState: state,
		tunnelURL:   o.TunnelURL,
		tunnelErr:   o.TunnelErr,
		dirty:       true,
	}
}

// Init starts the listeners.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{waitAudit(m.opts.AuditCh), waitTunnel(m.opts.TunnelCh), dismissBanner()}
	if m.opts.StatsFn != nil {
		fn := m.opts.StatsFn
		cmds = append(cmds, func() tea.Msg {
			files, bytes := fn()
			return statsMsg{files: files, bytes: bytes}
		})
	}
	// Safety net for terminals that never answer the size query.
	cmds = append(cmds, tea.Tick(3*time.Second, func(time.Time) tea.Msg { return sizeFallback{} }))
	return tea.Batch(cmds...)
}

func waitAudit(ch <-chan audit.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return auditMsg(ev)
	}
}

func waitTunnel(ch <-chan tunnel.Status) tea.Cmd {
	return func() tea.Msg {
		st, ok := <-ch
		if !ok {
			return nil
		}
		return tunnelMsg(st)
	}
}

func dismissBanner() tea.Cmd {
	return tea.Tick(12*time.Second, func(t time.Time) tea.Msg { return bannerDone{} })
}

// Update handles messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resize()
		m.dirty = true
		return m, nil

	case tea.KeyMsg:
		return m.onKey(msg)

	case auditMsg:
		m.applyAudit(audit.Event(msg))
		m.dirty = true
		return m, waitAudit(m.opts.AuditCh)

	case tunnelMsg:
		m.tunnelState = msg.State
		if msg.URL != "" {
			m.tunnelURL = msg.URL
		}
		if msg.Err != "" {
			m.tunnelErr = msg.Err
		}
		m.dirty = true
		return m, waitTunnel(m.opts.TunnelCh)

	case bannerDone:
		m.banner = false
		m.dirty = true
		return m, nil

	case sizeFallback:
		if m.width == 0 || m.height == 0 {
			m.width, m.height = fallbackSize.w, fallbackSize.h
			m.resize()
			m.dirty = true
		}
		return m, nil

	case statsMsg:
		m.opts.FileCount = msg.files
		m.opts.DirSize = msg.bytes
		m.dirty = true
		return m, nil

	case statusMsg:
		m.status = string(msg)
		return m, nil
	}
	return m, nil
}

func (m Model) onKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.filterOn {
		switch msg.Type {
		case tea.KeyEnter:
			m.filterOn = false
			m.dirty = true
			return m, nil
		case tea.KeyEsc:
			m.filterOn = false
			m.filter = ""
			m.dirty = true
			return m, nil
		case tea.KeyBackspace:
			if len(m.filter) > 0 {
				m.filter = m.filter[:len(m.filter)-1]
			}
			m.dirty = true
			return m, nil
		case tea.KeyRunes:
			m.filter += string(msg.Runes)
			m.dirty = true
			return m, nil
		}
		return m, nil
	}

	switch msg.String() {
	case "q", "ctrl+c", "esc":
		m.banner = false
		if msg.String() == "q" || msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		m.dirty = true
		return m, nil
	case "t":
		if m.opts.OnToggle != nil {
			m.opts.OnToggle()
			m.status = "tunnel toggled"
		}
		return m, nil
	case "r":
		m.reveal = !m.reveal
		m.dirty = true
		return m, nil
	case "c":
		m.copy(m.opts.LocalURL)
		return m, nil
	case "u":
		if m.tunnelURL != "" {
			m.copy(m.tunnelURL + "/" + m.opts.Token)
		} else {
			m.status = "tunnel is not online yet"
		}
		return m, nil
	case "p":
		m.paused = !m.paused
		if !m.paused {
			m.logView.GotoBottom()
			m.actView.GotoBottom()
		}
		m.dirty = true
		return m, nil
	case "/":
		m.filterOn = true
		m.filter = ""
		m.dirty = true
		return m, nil
	case "tab":
		m.focusLog = !m.focusLog
		m.dirty = true
		return m, nil
	case "enter":
		if m.banner {
			m.banner = false
			m.dirty = true
		}
		return m, nil
	case "g", "home":
		if m.focusLog {
			m.logView.GotoTop()
		} else {
			m.actView.GotoTop()
		}
		return m, nil
	case "G", "end":
		if m.focusLog {
			m.logView.GotoBottom()
		} else {
			m.actView.GotoBottom()
		}
		return m, nil
	case "up", "k":
		if m.focusLog {
			m.logView.LineUp(1)
		} else {
			m.actView.LineUp(1)
		}
		return m, nil
	case "down", "j":
		if m.focusLog {
			m.logView.LineDown(1)
		} else {
			m.actView.LineDown(1)
		}
		return m, nil
	case "pgup", "b":
		if m.focusLog {
			m.logView.ViewUp()
		} else {
			m.actView.ViewUp()
		}
		return m, nil
	case "pgdown", "f", " ":
		if m.focusLog {
			m.logView.ViewDown()
		} else {
			m.actView.ViewDown()
		}
		return m, nil
	}
	return m, nil
}

func (m *Model) copy(url string) {
	if m.opts.OnCopy != nil {
		m.opts.OnCopy(url)
	}
	m.status = "copied to clipboard: " + shortURL(url)
	m.dirty = true
}

// applyAudit routes an audit event into the right pane. It must be a pointer
// receiver: the counters and buffers are stored on the model that returns to
// the Bubble Tea loop.
func (m *Model) applyAudit(e audit.Event) {
	if e.Source == "api" {
		m.requests++
		m.bytesIn += e.Bytes
		if e.Status >= 400 {
			m.errors++
		}
		line := formatAPILine(e)
		if !m.paused {
			m.logs = appendLine(m.logs, line)
		}
		return
	}
	m.extWrites++
	line := formatExternalLine(e)
	if !m.paused {
		m.acts = appendLine(m.acts, line)
	}
}

func appendLine(lines []logLine, l logLine) []logLine {
	lines = append(lines, l)
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines
}

// applyChange renders a raw filesystem change (from the watcher) in the
// activity pane.
func (m *Model) resize() {
	headerH := 8
	footerH := 1
	bodyH := m.height - headerH - footerH
	if bodyH < 6 {
		bodyH = 6
	}
	sideBySide := m.width >= 110
	if sideBySide {
		w := (m.width - 6) / 2
		m.logView.Width = w
		m.actView.Width = w
		m.logView.Height = bodyH - 2
		m.actView.Height = bodyH - 2
	} else {
		m.logView.Width = m.width - 4
		m.actView.Width = m.width - 4
		m.logView.Height = bodyH/2 - 1
		m.actView.Height = bodyH/2 - 1
	}
}

// RefreshContent rebuilds viewport contents. Called from View when dirty.
func (m *Model) RefreshContent() {
	m.logView.SetContent(joinLines(m.filterLines(m.logs)))
	m.actView.SetContent(joinLines(m.activityLines()))
	if !m.paused {
		m.logView.GotoBottom()
		m.actView.GotoBottom()
	}
	m.dirty = false
}

func (m *Model) activityLines() []string {
	if len(m.acts) == 0 {
		return []string{dimStyle.Render("no changes yet — edits made by the bot and by other programs show up here")}
	}
	out := make([]string, 0, len(m.acts))
	for _, l := range m.acts {
		out = append(out, l.styled)
	}
	return out
}

func (m *Model) filterLines(lines []logLine) []string {
	if m.filter == "" {
		out := make([]string, 0, len(lines))
		for _, l := range lines {
			out = append(out, l.styled)
		}
		if len(out) == 0 {
			out = append(out, dimStyle.Render("waiting for requests…"))
		}
		return out
	}
	needle := strings.ToLower(m.filter)
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.Contains(strings.ToLower(l.plain), needle) {
			out = append(out, l.styled)
		}
	}
	if len(out) == 0 {
		out = append(out, dimStyle.Render("no requests match this filter"))
	}
	return out
}

func joinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// ---------- rendering ----------

var (
	titleStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86")).Padding(0, 1)
	labelStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("244")).Width(9)
	valueStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	urlStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("120"))
	tokenStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	okStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	warnStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("220"))
	badStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	dimStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	boxStyle     = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1)
	paneStyle    = lipgloss.NewStyle().Border(lipgloss.RoundedBorder())
	paneTitle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86")).Padding(0, 1)
	statusBarSty = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("236")).Padding(0, 1)
	bannerSty    = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(lipgloss.Color("86")).Padding(1, 3)
)

func (m Model) View() string {
	if m.width == 0 {
		return "starting filegate…"
	}
	if m.dirty {
		mm := m
		mm.RefreshContent()
		m = mm
	}
	var b strings.Builder
	b.WriteString(m.header())
	b.WriteString("\n")
	b.WriteString(m.body())
	b.WriteString("\n")
	b.WriteString(m.footer())
	if m.banner {
		b.WriteString("\n")
		b.WriteString(m.bannerBox())
	}
	return b.String()
}

func (m Model) header() string {
	rows := []string{
		m.kv("folder", fmt.Sprintf("%s   (%d files, %s)", m.opts.Root, m.opts.FileCount, humanBytes(m.opts.DirSize))),
		m.kv("local", m.opts.LocalURL),
		m.kv("tunnel", m.tunnelLine()),
		m.kv("token", m.tokenLine()),
		m.kv("stats", fmt.Sprintf("%d requests  ·  %d external changes  ·  %d errors  ·  up %s",
			m.requests, m.extWrites, m.errors, time.Since(m.opts.Started).Truncate(time.Second))),
	}
	content := strings.Join(rows, "\n")
	return titleStyle.Render("FileGate") + "\n" + content
}

func (m Model) kv(k, v string) string {
	return labelStyle.Render(k) + " " + valueStyle.Render(v)
}

func (m Model) tokenLine() string {
	if m.reveal {
		return tokenStyle.Render(m.opts.Token)
	}
	return dimStyle.Render(strings.Repeat("•", 12) + "  (press r to reveal, c to copy the API URL)")
}

func (m Model) tunnelLine() string {
	switch m.tunnelState {
	case "online":
		return okStyle.Render("online  ") + urlStyle.Render(m.tunnelURL)
	case "starting":
		return warnStyle.Render("connecting to Cloudflare…")
	case "downloading":
		return warnStyle.Render("downloading cloudflared…")
	case "error":
		return badStyle.Render("error: " + firstLine(m.tunnelErr))
	default:
		return dimStyle.Render("off  (press t to start)")
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 90 {
		s = s[:90] + "…"
	}
	if s == "" {
		s = "unknown"
	}
	return s
}

func (m Model) body() string {
	logTitle := paneTitle.Render("API requests (live)")
	actTitle := paneTitle.Render("Folder activity (api + external)")
	if m.filter != "" {
		logTitle += dimStyle.Render("   filter: " + m.filter)
	}
	if m.paused {
		logTitle += warnStyle.Render("  [paused]")
	}
	logBody := logTitle + "\n" + m.logView.View()
	actBody := actTitle + "\n" + m.actView.View()
	var panes string
	if m.width >= 110 {
		w := (m.width - 6) / 2
		left := paneStyle.Width(w).Height(m.logView.Height + 2).Render(logBody)
		right := paneStyle.Width(w).Height(m.actView.Height + 2).Render(actBody)
		panes = lipgloss.JoinHorizontal(lipgloss.Top, left, right)
	} else {
		panes = paneStyle.Render(logBody) + "\n" + paneStyle.Render(actBody)
	}
	return panes
}

func (m Model) footer() string {
	keys := []string{"q quit", "t tunnel", "c copy URL", "u copy bot URL", "r token", "/ filter", "p pause", "tab pane", "↑↓ scroll"}
	if m.filterOn {
		return statusBarSty.Render("filter: " + m.filter + "▌")
	}
	if m.status != "" {
		return statusBarSty.Render(m.status + "   ·   " + strings.Join(keys, "  "))
	}
	return statusBarSty.Render(strings.Join(keys, "  "))
}

func (m Model) bannerBox() string {
	lines := []string{
		urlStyle.Render("Give this URL to your chatbot — it is the only thing it needs:"),
		"",
		lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("120")).Render(m.opts.LocalURL),
		"",
		dimStyle.Render("Anyone with this URL can read, edit and delete files in the folder above."),
		dimStyle.Render("Press t to cut the tunnel, r to rotate… keep the audit log for a full history."),
		dimStyle.Render("Press Enter to dismiss."),
	}
	return bannerSty.Render(strings.Join(lines, "\n"))
}

// ---------- line formatting ----------

func formatAPILine(e audit.Event) logLine {
	ts := e.TS.Local().Format("15:04:05")
	kind := pad(e.Kind, 7)
	path := pad(shortPath(e.Path), 34)
	status := pad(fmt.Sprintf("%d", e.Status), 4)
	size := pad(humanBytes(e.Bytes), 8)
	dur := pad(fmt.Sprintf("%dms", e.DurMS), 7)
	src := ""
	if e.Detail != "" {
		src = " " + e.Detail
	}
	plain := fmt.Sprintf("%s %s %s %s %s %s%s", ts, kind, path, status, size, dur, src)

	var statusSty lipgloss.Style
	switch {
	case e.Status >= 500:
		statusSty = badStyle
	case e.Status >= 400:
		statusSty = warnStyle
	default:
		statusSty = okStyle
	}
	var kindSty lipgloss.Style
	switch e.Kind {
	case "write", "delete", "mkdir", "move":
		kindSty = lipgloss.NewStyle().Foreground(lipgloss.Color("213"))
	default:
		kindSty = dimStyle
	}
	styled := fmt.Sprintf("%s %s %s %s %s %s%s",
		dimStyle.Render(ts),
		kindSty.Render(kind),
		valueStyle.Render(path),
		statusSty.Render(status),
		dimStyle.Render(size),
		dimStyle.Render(dur),
		dimStyle.Render(src),
	)
	return logLine{plain: plain, styled: styled}
}

func formatExternalLine(e audit.Event) logLine {
	ts := e.TS.Local().Format("15:04:05")
	kind := pad(e.Kind, 9)
	path := shortPath(e.Path)
	plain := fmt.Sprintf("%s %s %s", ts, kind, path)
	styled := fmt.Sprintf("%s %s %s",
		dimStyle.Render(ts),
		lipgloss.NewStyle().Foreground(lipgloss.Color("45")).Render(kind),
		valueStyle.Render(path),
	)
	return logLine{plain: plain, styled: styled}
}

func pad(s string, n int) string {
	if len(s) > n {
		if n > 1 {
			return s[:n-1] + "…"
		}
		return s
	}
	return s + strings.Repeat(" ", n-len(s))
}

func shortPath(p string) string {
	if p == "" {
		return "-"
	}
	if len(p) > 42 {
		return "…" + p[len(p)-41:]
	}
	return p
}

func shortURL(u string) string {
	if len(u) > 48 {
		return u[:45] + "…"
	}
	return u
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit && exp < 4; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
