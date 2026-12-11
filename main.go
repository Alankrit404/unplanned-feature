// Command filegate serves one folder over HTTP so a chatbot can read, edit and
// write its files through a single URL that already contains the credential.
//
//	filegate /path/to/folder
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"filegate/internal/audit"
	"filegate/internal/filestore"
	"filegate/internal/server"
	"filegate/internal/tunnel"
	"filegate/internal/ui"
	"filegate/internal/watch"
)

const version = "1.0.0"

// tokenPrefix marks FileGate master tokens so they are easy to recognise in
// logs and in a URL.
const tokenPrefix = "fg_"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "filegate: "+err.Error())
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("filegate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	port := fs.Int("port", 7788, "TCP port for the local API (0 picks a free port)")
	host := fs.String("host", "127.0.0.1", "interface to bind (0.0.0.0 also exposes it on your LAN)")
	tokenFlag := fs.String("token", "", "master token to use (default: the saved token for this folder, or a new random one)")
	resetToken := fs.Bool("reset-token", false, "generate a fresh token for this folder and forget the saved one")
	noTunnel := fs.Bool("no-tunnel", false, "do not start the Cloudflare tunnel")
	cloudflared := fs.String("cloudflared", "auto", "path to a cloudflared binary, or \"auto\" to find or download one")
	headless := fs.Bool("headless", false, "no TUI; plain log lines (also chosen automatically without a terminal)")
	stateDir := fs.String("state-dir", defaultStateDir(), "where the token, audit log, bot prompt and cloudflared live")
	maxUpload := fs.Int64("max-upload", 0, "reject request bodies larger than this many bytes (0 = unlimited)")
	showVersion := fs.Bool("version", false, "print the version and exit")
	quiet := fs.Bool("quiet", false, "do not print the startup banner")
	fs.Usage = func() { usage(fs) }
	// Go's flag package stops at the first non-flag argument, so
	// "filegate /path --port 8080" would silently ignore the flags. Reorder
	// arguments so the folder always ends up last.
	if err := fs.Parse(reorderArgs(os.Args[1:])); err != nil {
		return err
	}
	if *showVersion {
		fmt.Printf("filegate %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return nil
	}

	folder := "."
	if fs.NArg() > 0 {
		folder = fs.Arg(0)
	}
	root, err := filepath.Abs(folder)
	if err != nil {
		return err
	}
	if _, err := os.Stat(root); err != nil {
		return fmt.Errorf("folder %s: %w", root, err)
	}

	binDir := filepath.Join(*stateDir, "bin")
	auditDir := filepath.Join(*stateDir, "audit")

	// Token: flag, then environment, then the saved one for this folder,
	// then a new random one which is saved for next time.
	token := strings.TrimSpace(*tokenFlag)
	tokenSource := "--token"
	if token == "" {
		token = strings.TrimSpace(os.Getenv("FILEGATE_TOKEN"))
		tokenSource = "FILEGATE_TOKEN"
	}
	if token == "" && !*resetToken {
		token = loadToken(*stateDir, root)
		tokenSource = "saved"
	}
	if token == "" {
		token, err = newToken()
		if err != nil {
			return err
		}
		tokenSource = "generated"
	}
	saveToken(*stateDir, root, token)

	store, err := filestore.New(root, 16<<20)
	if err != nil {
		return err
	}

	logger, err := audit.New(auditDir)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}

	// Filesystem changes not caused by the API are logged as external events.
	watchCh := make(chan watch.Change, 1024)
	watcher, err := watch.New(store.Root(), watchCh)
	if err != nil {
		fmt.Fprintf(os.Stderr, "filegate: folder watching disabled: %v\n", err)
	} else {
		defer watcher.Close()
		go func() {
			for ch := range watchCh {
				logger.Log(audit.Event{
					Source:  "external",
					Kind:    ch.Op,
					Path:    ch.Rel,
					AbsPath: ch.Path,
					Detail:  externalDetail(ch),
				})
			}
		}()
	}

	// The watcher tells the folder-change feed to ignore paths the API itself
	// wrote. If the watcher could not start, writes still work.
	var touch func(abs string)
	if watcher != nil {
		touch = func(abs string) { watcher.Suppress(abs, 3*time.Second) }
	}

	srv := server.New(server.Options{
		Store:   store,
		Audit:   logger,
		Token:   token,
		Root:    store.Root(),
		Started: time.Now(),
		MaxBody: *maxUpload,
		Touch:   touch,
	})

	ln, err := net.Listen("tcp", net.JoinHostPort(*host, fmt.Sprint(*port)))
	if err != nil {
		return fmt.Errorf("cannot listen on %s:%d: %w", *host, *port, err)
	}
	if ln.Addr().(*net.TCPAddr).Port == 0 {
		return errors.New("unexpected: listener reports port 0")
	}
	realPort := ln.Addr().(*net.TCPAddr).Port

	httpServer := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpServer.Serve(ln) }()

	// The URL a person or a bot on this machine uses; 0.0.0.0 is a bind
	// address, not something you can connect to, so show loopback instead.
	displayHost := *host
	if displayHost == "0.0.0.0" || displayHost == "::" || displayHost == "" {
		displayHost = "127.0.0.1"
	}
	botURL := "http://" + net.JoinHostPort(displayHost, fmt.Sprint(realPort)) + "/" + token

	logger.Log(audit.Event{
		Source: "system",
		Kind:   "server",
		Path:   store.Root(),
		Detail: fmt.Sprintf("listening on %s port %d, token %s", *host, realPort, token),
	})

	// Cloudflare quick tunnel so a cloud-hosted chatbot can reach this machine.
	tun := tunnel.New(*cloudflared, realPort, binDir)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Surface a server failure instead of leaving the UI running with no API.
	go func() {
		if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "filegate: API server stopped: %v\n", err)
			stop()
		}
	}()

	tunnelSrc := tun.Events()
	uiTunnelCh := make(chan tunnel.Status, 32) // UI / headless
	promptCh := make(chan tunnel.Status, 8)    // bot-prompt refresh

	tunnelActive := !*noTunnel
	if !tunnelActive {
		tun.Stop()
		logger.Log(audit.Event{Source: "system", Kind: "tunnel", Detail: "disabled with --no-tunnel"})
	}
	// Single reader of the tunnel status stream, fanned out to the audit log,
	// the UI, and the prompt writer.
	go func() {
		for st := range tunnelSrc {
			logger.Log(audit.Event{
				Source: "tunnel",
				Kind:   "tunnel",
				Path:   st.URL,
				Detail: st.State + tunnelErrSuffix(st.Err),
			})
			for _, ch := range []chan tunnel.Status{uiTunnelCh, promptCh} {
				select {
				case ch <- st:
				default:
				}
			}
		}
	}()
	if tunnelActive {
		if err := tun.Start(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "filegate: tunnel error: %v\n", err)
			fmt.Fprintln(os.Stderr, "filegate: the local API still works; a chatbot on this machine or your LAN can reach it.")
		}
	}

	// Save the paste-ready prompt for the chatbot, with the real URL in it.
	promptPath := filepath.Join(*stateDir, "bot-prompt.txt")
	writePrompt := func(url string) {
		_ = os.WriteFile(promptPath, []byte(server.BotPromptText(url, store.Root())), 0o644)
	}
	writePrompt(botURL)
	if tunnelActive {
		go func() {
			for st := range promptCh {
				if st.State == "online" && st.URL != "" {
					writePrompt(st.URL + "/" + token)
					break
				}
			}
		}()
	}

	auditCh, unsub := logger.Subscribe()
	defer unsub()

	if *headless || !isTerminal(os.Stdout) {
		if err := runHeadless(ctx, headlessRunner{
			banner:    bannerText(botURL, store.Root(), promptPath, *stateDir, tokenSource),
			auditCh:   auditCh,
			tunnelCh:  uiTunnelCh,
			quiet:     *quiet,
			tunnelOff: !tunnelActive,
		}); err != nil {
			return err
		}
	} else {
		if err := runTUI(ctx, ui.Options{
			Root:        store.Root(),
			Token:       token,
			LocalURL:    botURL,
			TunnelURL:   tun.Status().URL,
			TunnelState: tun.Status().State,
			TunnelErr:   tun.Status().Err,
			AuditCh:     auditCh,
			TunnelCh:    uiTunnelCh,
			StatsFn:     func() (int, int64) { return folderStats(store.Root(), 200000) },
			Started:     time.Now(),
			OnToggle: func() {
				st := tun.Status()
				if st.State == "online" || st.State == "starting" || st.State == "downloading" {
					tun.Stop()
					return
				}
				if err := tun.Restart(ctx); err != nil {
					fmt.Fprintf(os.Stderr, "filegate: %v\n", err)
				}
			},
			OnCopy: func(url string) {
				fmt.Fprint(os.Stdout, osc52(url))
			},
		}); err != nil {
			return err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	tun.Shutdown()
	if watcher != nil {
		_ = watcher.Close()
	}
	logger.Log(audit.Event{Source: "system", Kind: "server", Detail: "stopped"})
	_ = logger.Close()
	_ = serveErr
	return nil
}

// ---------- helpers ----------

func tunnelErrSuffix(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func externalDetail(ch watch.Change) string {
	if ch.Dir {
		return "directory " + ch.Op
	}
	return ch.Op
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// reorderArgs moves the first non-flag argument (the folder to serve) to the
// end of the argument list. Flags that take a separate value keep that value
// immediately after them, so nothing is consumed by mistake.
func reorderArgs(args []string) []string {
	boolFlags := map[string]bool{
		"reset-token": true,
		"no-tunnel":   true,
		"headless":    true,
		"version":     true,
		"quiet":       true,
	}
	out := make([]string, 0, len(args)+1)
	var folder string
	haveFolder := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			out = append(out, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") {
				continue // value is inline, e.g. --port=8080
			}
			if boolFlags[name] {
				continue // boolean flag, no value
			}
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if !haveFolder {
			folder = a
			haveFolder = true
			continue
		}
		out = append(out, a)
	}
	if haveFolder {
		out = append(out, folder)
	}
	return out
}

func defaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".filegate"
	}
	return filepath.Join(home, ".filegate")
}

// newToken returns a URL-safe master token. The alphabet omits characters that
// are easy to confuse when a URL is copied by hand (l, 1, 0, O, I).
func newToken() (string, error) {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHIJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 24)
	for i := range b {
		idx, err := randIndex(len(alphabet))
		if err != nil {
			return "", err
		}
		b[i] = alphabet[idx]
	}
	return tokenPrefix + string(b), nil
}

// randIndex returns an unbiased random index below n.
func randIndex(n int) (int, error) {
	limit := 255 - (256 % n)
	buf := make([]byte, 1)
	for {
		if _, err := rand.Read(buf); err != nil {
			return 0, err
		}
		if int(buf[0]) < limit {
			return int(buf[0]) % n, nil
		}
	}
}

type stateFile struct {
	Tokens map[string]string `json:"tokens"`
}

func statePath(dir string) string { return filepath.Join(dir, "state.json") }

func loadToken(dir, root string) string {
	data, err := os.ReadFile(statePath(dir))
	if err != nil {
		return ""
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return ""
	}
	return st.Tokens[root]
}

func saveToken(dir, root, token string) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	st := stateFile{Tokens: map[string]string{}}
	if data, err := os.ReadFile(statePath(dir)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	if st.Tokens == nil {
		st.Tokens = map[string]string{}
	}
	st.Tokens[root] = token
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := statePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, statePath(dir))
}

// folderStats counts files and total bytes, giving up at the cap so startup
// stays instant on very large trees.
func folderStats(root string, cap int) (int, int64) {
	files, bytes := 0, int64(0)
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		files++
		bytes += info.Size()
		if files >= cap {
			return filepath.SkipDir
		}
		return nil
	})
	return files, bytes
}

// osc52 is the terminal escape sequence that puts text on the system clipboard
// without needing an external helper.
func osc52(text string) string {
	return "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
}

func usage(fs *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, `filegate %s - serve one folder to a chatbot over HTTP

USAGE
  filegate [flags] /path/to/folder        (defaults to the current directory)

FLAGS
`, version)
	fs.PrintDefaults()
	fmt.Fprint(os.Stderr, `
WHAT IT DOES
  Starts a local HTTP API for the folder and prints one URL that already
  contains the master token. Give that URL to a chatbot: it can then list,
  read, edit, create, move, delete and search the files.

  By default a Cloudflare quick tunnel is started as well, so a chatbot running
  in the cloud can reach the API on this machine. Use --no-tunnel for a
  local-only API, or --cloudflared=/path/to/cloudflared to use your own binary.

EXAMPLES
  filegate ~/projects/myapp
  filegate . --port 8080 --no-tunnel
  filegate /srv/data --host 0.0.0.0 --token fg_mySecretToken
  filegate /srv/data --headless --quiet        # for systemd / scripts

LIVE UI
  q quit · t tunnel on/off · c copy API URL · u copy chatbot URL · r show token
  / filter · p pause · tab switch pane · arrows scroll

SAFETY
  The URL grants full read/write/delete access to the folder for anyone who
  has it. Everything that happens is recorded in the audit log:
  <state-dir>/audit/audit-YYYY-MM-DD.jsonl
`)
}

func bannerText(botURL, root, promptPath, stateDir, tokenSource string) string {
	var tokenNote string
	switch tokenSource {
	case "generated":
		tokenNote = "a new master token was generated and saved for this folder"
	case "saved":
		tokenNote = "master token restored from your previous run of this folder"
	case "FILEGATE_TOKEN":
		tokenNote = "master token taken from the FILEGATE_TOKEN environment variable"
	default:
		tokenNote = "master token taken from the --token flag"
	}
	return fmt.Sprintf(`
  FileGate is serving %s

  API URL (already contains the master token — this is all the chatbot needs):

    %s

  %s
  Audit log: %s
  Bot prompt: %s

  Tee the log: add --headless. Stop with Ctrl-C.
`, root, botURL, tokenNote, filepath.Join(stateDir, "audit"), promptPath)
}

func writeBanner(w io.Writer, s string) {
	fmt.Fprint(w, s)
}
