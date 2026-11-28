// Package agentbin embeds the Linux builds of adf-agent that adf installs into desktops.
package agentbin

import (
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

//go:generate sh ../../scripts/build-agent.sh

//go:embed all:payload
var payload embed.FS

// ErrMissing means this adf was built without the agent for that architecture.
var ErrMissing = errors.New("this adf was built without the guest agent (run scripts/build-agent.sh before go build)")

// GoArch maps `uname -m` output to a Go architecture name.
func GoArch(uname string) (string, error) {
	switch uname {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("no guest agent for architecture %q", uname)
}

// Binary returns the agent executable for a guest architecture, as `uname -m` prints it.
func Binary(uname string) ([]byte, error) {
	arch, err := GoArch(uname)
	if err != nil {
		return nil, err
	}
	gz, err := payload.ReadFile("payload/adf-agent-linux-" + arch + ".gz")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("embedded agent: %w", err)
	}
	return io.ReadAll(r)
}

// Available reports whether any agent build is embedded.
func Available() bool {
	entries, _ := payload.ReadDir("payload")
	for _, e := range entries {
		if e.Name() != "README.md" {
			return true
		}
	}
	return false
}
