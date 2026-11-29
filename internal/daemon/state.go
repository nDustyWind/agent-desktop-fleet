package daemon

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/httpauth"
)

// State is what a running daemon publishes for clients: where its API is and the token for
// it. The file is readable only by the user (on Windows, through the profile's ACL), which
// is what makes the token a secret.
type State struct {
	PID        int    `json:"pid"`
	Version    string `json:"version"`
	APIURL     string `json:"api_url"`
	Token      string `json:"token"`
	ConsoleURL string `json:"console_url,omitempty"`
	StartedAt  string `json:"started_at"`
}

// Dir returns adf's per-user directory: %AppData%\adf on Windows, ~/Library/Application
// Support/adf on macOS and ~/.config/adf on Linux, or ADF_HOME when set (for separate
// fleets and tests). The activity log lives there too.
func Dir() (string, error) { return activity.Dir() }

func statePath(dir string) string { return filepath.Join(dir, "daemon.json") }
func lockPath(dir string) string  { return filepath.Join(dir, "daemon.lock") }

// LogPath is where a daemon started in the background writes its log.
func LogPath(dir string) string { return filepath.Join(dir, "daemon.log") }

// ReadState returns the published state, or an error wrapping fs.ErrNotExist.
func ReadState(dir string) (State, error) {
	b, err := os.ReadFile(statePath(dir))
	if err != nil {
		return State{}, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return State{}, fmt.Errorf("read %s: %w", statePath(dir), err)
	}
	return s, nil
}

func writeState(dir string, s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = makePrivate(tmp)
	return os.Rename(tmp, statePath(dir))
}

// removeState deletes the state file if it still describes this process.
func removeState(dir string, pid int) {
	if s, err := ReadState(dir); err == nil && s.PID == pid {
		_ = os.Remove(statePath(dir))
	}
}

// consoleTokenName is the file in adf's folder that holds the console's token.
const consoleTokenName = "console.token"

// tokenMaxAge is how long a kept token is used before the next daemon start replaces it, so
// that a console link that leaked (a screenshot, a shared terminal) does not stay valid forever.
var tokenMaxAge = 30 * 24 * time.Hour

// stableToken returns the token kept in dir/name, creating it on first use and replacing it
// when it is older than tokenMaxAge. The console's link carries one, and a page that stays
// open across a daemon restart (or a bookmarked link) would be refused for good if every start
// made a new one. The file is private to the current user: 0600 on Unix, and on Windows an
// access list with only that user.
func stableToken(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) < tokenMaxAge {
		if b, err := os.ReadFile(path); err == nil {
			if t := strings.TrimSpace(string(b)); len(t) == 64 {
				if _, herr := hex.DecodeString(t); herr == nil {
					return t, nil
				}
			}
		}
	}
	return writeToken(dir, name)
}

// RotateConsoleToken replaces the console token with a new one and returns it. The running
// daemon keeps serving the old token until it restarts, so callers restart it afterwards.
func RotateConsoleToken(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return writeToken(dir, consoleTokenName)
}

func writeToken(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	t, err := httpauth.NewToken()
	if err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(t+"\n"), 0o600); err != nil {
		return "", err
	}
	// Before the rename, so the token is never in a file other users can read. A failure is
	// not fatal: the file is in the user's profile, which is private by default.
	_ = makePrivate(tmp)
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	return t, nil
}

// ErrRunning means another daemon holds the lock.
var ErrRunning = errors.New("an adf daemon is already running")

// acquire takes the single-daemon lock, which is held until the returned file is closed.
func acquire(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, ErrRunning
	}
	return f, nil
}
