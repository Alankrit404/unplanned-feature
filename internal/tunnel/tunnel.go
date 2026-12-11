// Package tunnel manages a Cloudflare quick tunnel so a cloud-hosted chatbot
// can reach an API running on this machine. It prefers a cloudflared binary
// already on PATH and otherwise downloads the official release once.
package tunnel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Status is the current tunnel state.
type Status struct {
	State string `json:"state"` // off | starting | downloading | online | error
	URL   string `json:"url,omitempty"`
	Err   string `json:"error,omitempty"`
}

// Tunnel owns one cloudflared process serving the local port.
type Tunnel struct {
	mu       sync.Mutex
	explicit string // --cloudflared value: "" (auto), "auto", or a path
	binDir   string
	port     int

	cmd      *exec.Cmd
	cancel   context.CancelFunc
	binary   string
	url      string
	state    string
	err      string
	starts   int
	shutdown bool
	events   chan Status
}

var urlRE = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// New prepares a tunnel manager.
func New(explicit string, port int, binDir string) *Tunnel {
	return &Tunnel{
		explicit: explicit,
		port:     port,
		binDir:   binDir,
		state:    "off",
		events:   make(chan Status, 16),
	}
}

// Events streams state changes.
func (t *Tunnel) Events() <-chan Status { return t.events }

// Status returns the current state.
func (t *Tunnel) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Status{State: t.state, URL: t.url, Err: t.err}
}

func (t *Tunnel) setState(state, url, errMsg string) {
	t.mu.Lock()
	if state != "" {
		t.state = state
	}
	if url != "" {
		t.url = url
	}
	t.err = errMsg
	snap := Status{State: t.state, URL: t.url, Err: t.err}
	t.mu.Unlock()
	select {
	case t.events <- snap:
	default:
	}
}

// CloudflaredPath locates or downloads cloudflared and returns its path.
// explicit may be "" (auto), "auto", or an explicit path to the binary.
func CloudflaredPath(explicit, binDir string) (string, error) {
	if explicit != "" && explicit != "auto" {
		if fi, err := os.Stat(explicit); err == nil && !fi.IsDir() {
			if err := ensureExecutable(explicit); err != nil {
				return "", err
			}
			return explicit, nil
		}
		return "", fmt.Errorf("cloudflared not found at %s", explicit)
	}
	if p, err := exec.LookPath("cloudflared"); err == nil {
		return p, nil
	}
	local := filepath.Join(binDir, "cloudflared")
	if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
		if err := ensureExecutable(local); err == nil {
			return local, nil
		}
	}
	if err := downloadCloudflared(local); err != nil {
		return "", err
	}
	return local, nil
}

// HaveCloudflared reports whether a binary is already available locally,
// without downloading anything.
func HaveCloudflared(explicit, binDir string) bool {
	if explicit != "" && explicit != "auto" {
		if fi, err := os.Stat(explicit); err == nil && !fi.IsDir() {
			return true
		}
		return false
	}
	if _, err := exec.LookPath("cloudflared"); err == nil {
		return true
	}
	if fi, err := os.Stat(filepath.Join(binDir, "cloudflared")); err == nil && !fi.IsDir() {
		return true
	}
	return false
}

func ensureExecutable(path string) error {
	if err := os.Chmod(path, 0o755); err != nil {
		return fmt.Errorf("cannot make %s executable: %w", path, err)
	}
	return nil
}

func downloadCloudflared(dest string) error {
	arch, err := cloudflaredArch()
	if err != nil {
		return err
	}
	url := fmt.Sprintf("https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-%s", arch)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".download"
	if err := fetchToFile(url, tmp); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("downloading cloudflared failed: %w", err)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	out, err := exec.Command(dest, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("downloaded cloudflared does not run: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func fetchToFile(url, dest string) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "filegate/1.0")
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.Copy(f, resp.Body); err != nil {
		return err
	}
	return f.Sync()
}

func cloudflaredArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "linux-amd64", nil
	case "arm64":
		return "linux-arm64", nil
	case "arm":
		return "linux-arm", nil
	case "386":
		return "linux-386", nil
	}
	return "", fmt.Errorf("no cloudflared build for architecture %s", runtime.GOARCH)
}

// Start launches cloudflared (downloading it if needed) and keeps it running.
func (t *Tunnel) Start(ctx context.Context) error {
	t.mu.Lock()
	if t.shutdown {
		t.mu.Unlock()
		return errors.New("tunnel manager is shut down")
	}
	t.mu.Unlock()

	t.setState("starting", "", "")
	if !HaveCloudflared(t.explicit, t.binDir) {
		t.setState("downloading", "", "")
	}
	bin, err := CloudflaredPath(t.explicit, t.binDir)
	if err != nil {
		t.setState("error", "", err.Error())
		return err
	}
	t.mu.Lock()
	t.binary = bin
	t.mu.Unlock()

	runCtx, cancel := context.WithCancel(ctx)
	t.mu.Lock()
	t.cancel = cancel
	t.mu.Unlock()
	go t.run(runCtx, bin)
	return nil
}

func (t *Tunnel) run(ctx context.Context, bin string) {
	backoff := 2 * time.Second
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return
		}
		if attempt > 0 {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff *= 2
		}
		url, exitCh, err := t.spawn(ctx, bin)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			t.setState("error", "", err.Error())
			continue
		}
		if url == "" {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		backoff = 2 * time.Second
		t.setState("online", url, "")
		t.mu.Lock()
		t.starts++
		t.mu.Unlock()

		// Wait for the process to exit or for a stop request.
		select {
		case <-exitCh:
			if ctx.Err() != nil {
				return
			}
			continue // crashed, retry with backoff
		case <-ctx.Done():
			return
		}
	}
	t.setState("error", "", "cloudflared keeps exiting; tunnel disabled (press t to retry)")
}

// spawn runs one cloudflared process and waits for it to print its URL.
// It returns the public URL, a channel that fires when the process exits,
// and any startup error.
func (t *Tunnel) spawn(ctx context.Context, bin string) (string, <-chan error, error) {
	localURL := fmt.Sprintf("http://127.0.0.1:%d", t.port)
	cmd := exec.CommandContext(ctx, bin, "tunnel", "--url", localURL, "--no-autoupdate", "--loglevel", "info")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = os.Environ()
	t.mu.Lock()
	t.cmd = cmd
	t.mu.Unlock()

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("cannot start cloudflared: %w", err)
	}

	var (
		wg      sync.WaitGroup
		found   = make(chan string, 1)
		lastErr string
	)
	wg.Add(2)
	scan := func(r io.Reader) {
		defer wg.Done()
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if m := urlRE.FindString(line); m != "" {
				select {
				case found <- m:
				default:
				}
			}
			low := strings.ToLower(line)
			if strings.Contains(low, "error") || strings.Contains(low, "failed") {
				lastErr = line
			}
		}
	}
	go scan(stdout)
	go scan(stderr)

	exitCh := make(chan error, 1)
	go func() {
		wg.Wait() // let the log readers drain first
		exitCh <- cmd.Wait()
	}()

	select {
	case u := <-found:
		return u, exitCh, nil
	case err := <-exitCh:
		if ctx.Err() != nil {
			return "", exitCh, nil
		}
		if err != nil && lastErr != "" {
			return "", exitCh, errors.New(lastErr)
		}
		if err != nil {
			return "", exitCh, err
		}
		return "", exitCh, errors.New("cloudflared exited before printing a URL")
	case <-ctx.Done():
		t.kill()
		return "", exitCh, nil
	}
}

// Stop turns the tunnel off. It can be started again with Start/Restart.
func (t *Tunnel) Stop() {
	t.mu.Lock()
	cancel := t.cancel
	t.cancel = nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	t.kill()
	t.setState("off", "", "")
}

// Restart is used by the UI's tunnel toggle.
func (t *Tunnel) Restart(ctx context.Context) error {
	t.Stop()
	time.Sleep(150 * time.Millisecond)
	return t.Start(ctx)
}

// Shutdown stops the tunnel for good.
func (t *Tunnel) Shutdown() {
	t.mu.Lock()
	t.shutdown = true
	t.mu.Unlock()
	t.Stop()
}

func (t *Tunnel) kill() {
	t.mu.Lock()
	cmd := t.cmd
	t.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Kill the whole process group; cloudflared may spawn helpers.
	if pgid, err := syscall.Getpgid(cmd.Process.Pid); err == nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}
