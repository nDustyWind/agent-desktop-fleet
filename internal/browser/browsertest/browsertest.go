// Package browsertest finds and starts a local Chromium (Chrome, Edge or Chromium) in
// headless mode for tests of the browser layer.
package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Find returns a Chromium-based browser on this computer, ADF_TEST_CHROME first, or "".
func Find() string {
	if p := os.Getenv("ADF_TEST_CHROME"); p != "" {
		return p
	}
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			base := os.Getenv(env)
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
				filepath.Join(base, `Chromium\Application\chrome.exe`))
		}
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		}
	default:
		for _, n := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "microsoft-edge"} {
			if p, err := exec.LookPath(n); err == nil {
				candidates = append(candidates, p)
			}
		}
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

// Browser is a running headless browser.
type Browser struct {
	Addr string // DevTools address, 127.0.0.1:PORT
	Port int
	cmd  *exec.Cmd
	dir  string
}

// Start launches bin headless with DevTools on a free port.
func Start(bin string) (*Browser, error) {
	dir, err := os.MkdirTemp("", "adf-chrome-test-")
	if err != nil {
		return nil, err
	}
	args := []string{"--headless=new", "--remote-debugging-port=0", "--user-data-dir=" + dir,
		"--no-first-run", "--no-default-browser-check", "--disable-gpu", "--disable-extensions",
		"--disable-background-timer-throttling", "--disable-renderer-backgrounding",
		"--disable-features=Translate,msEdgeSidebarV2,EdgeCollections", "about:blank"}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		args = append(args, "--no-sandbox")
	}
	cmd := exec.Command(bin, args...)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	b := &Browser{cmd: cmd, dir: dir}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
		if err == nil {
			if port, _, ok := strings.Cut(string(data), "\n"); ok && port != "" {
				b.Addr = "127.0.0.1:" + strings.TrimSpace(port)
				for _, c := range strings.TrimSpace(port) {
					b.Port = b.Port*10 + int(c-'0')
				}
				return b, nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	b.Stop()
	return nil, errors.New("the browser did not open its DevTools port")
}

// Stop kills the browser and removes its profile.
func (b *Browser) Stop() {
	_ = b.cmd.Process.Kill()
	_, _ = b.cmd.Process.Wait()
	for range 20 { // Windows keeps the profile locked for a moment after exit
		if os.RemoveAll(b.dir) == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}
