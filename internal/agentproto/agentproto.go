// Package agentproto is the wire protocol between adf on the host and adf-agent, the small
// program that runs inside each desktop. One byte stream (today the stdin and stdout of a
// long-lived runtime exec; later vsock or TCP) carries many concurrent requests, their
// responses and pushed events such as screen frames.
//
// Every frame is:
//
//	"AF" | uint32 header length | uint32 body length | header (JSON) | body (raw bytes)
//
// The JSON header says what the frame is; the body carries bulk bytes (stdin, stdout, images,
// files) without base64. The agent sends a hello frame as soon as it starts, before reading
// anything, so the host can tell within a moment whether the stream works at all.
package agentproto

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// AgentVersion is the version of adf-agent built from this source tree. The host installs
// its embedded agent into a desktop whose agent reports another version.
const AgentVersion = "0.3.0"

// Proto is the protocol revision. Both sides refuse a hello with another revision.
const Proto = 1

// Frame types.
const (
	TypeHello    = "hello"
	TypeRequest  = "req"
	TypeResponse = "res"
	TypeEvent    = "event"
	// TypeAuth is the host's first frame on a TCP connection; its params are AuthParams. The
	// agent answers with hello only when the token matches.
	TypeAuth = "auth"
)

// Methods the agent serves.
const (
	MethodPing        = "ping"
	MethodExec        = "exec"
	MethodCapture     = "capture"
	MethodStats       = "stats"
	MethodStreamStart = "stream_start"
	MethodStreamStop  = "stream_stop"
	MethodReadFile    = "read_file"
	MethodWriteFile   = "write_file"
)

// EventFrame is the method name of a pushed stream frame; its ID is the stream ID.
const EventFrame = "frame"

// Limits that protect both sides from a corrupt or hostile stream.
const (
	MaxHeader = 1 << 20
	MaxBody   = 256 << 20
)

var magic = [2]byte{'A', 'F'}

// ErrTransport marks a failure of the connection to the agent rather than of the work it
// was asked to do. Callers may fall back to another way of reaching the desktop.
var ErrTransport = errors.New("guest agent connection failed")

// ErrNotSent wraps ErrTransport when the request never reached the agent, so retrying it
// another way cannot run it twice.
var ErrNotSent = fmt.Errorf("%w before the request was sent", ErrTransport)

// Header is the JSON part of a frame.
type Header struct {
	Type   string          `json:"t"`
	ID     uint64          `json:"id,omitempty"`
	Method string          `json:"m,omitempty"`
	Params json.RawMessage `json:"p,omitempty"`
	Result json.RawMessage `json:"r,omitempty"`
	Error  *Error          `json:"e,omitempty"`
	N      int64           `json:"n,omitempty"` // ack frames: bytes consumed
}

// Error is a failure reported by the agent.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return "adf-agent: " + e.Code + ": " + e.Message }

// Error codes.
const (
	CodeBadRequest    = "bad_request"
	CodeUnknownMethod = "unknown_method"
	CodeFailed        = "failed"
	CodeUnsupported   = "unsupported"
	// CodeDenied and CodeLogin answer MethodOpen: refused by the egress rules, or an unknown
	// proxy login.
	CodeDenied = "denied"
	CodeLogin  = "login"
)

// WriteFrame writes one frame in a single Write call, so frames written under a caller's
// lock never interleave.
func WriteFrame(w io.Writer, h Header, body []byte) error {
	hdr, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if len(hdr) > MaxHeader || len(body) > MaxBody {
		return fmt.Errorf("frame too large: header %d bytes, body %d bytes", len(hdr), len(body))
	}
	buf := make([]byte, 0, 10+len(hdr)+len(body))
	buf = append(buf, magic[:]...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(hdr)))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(body)))
	buf = append(buf, hdr...)
	buf = append(buf, body...)
	_, err = w.Write(buf)
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r *bufio.Reader) (Header, []byte, error) {
	var pre [10]byte
	if _, err := io.ReadFull(r, pre[:]); err != nil {
		return Header{}, nil, err
	}
	if pre[0] != magic[0] || pre[1] != magic[1] {
		return Header{}, nil, fmt.Errorf("not an adf-agent frame (starts with %q)", pre[:2])
	}
	hl := binary.BigEndian.Uint32(pre[2:6])
	bl := binary.BigEndian.Uint32(pre[6:10])
	if hl > MaxHeader || bl > MaxBody {
		return Header{}, nil, fmt.Errorf("frame too large: header %d bytes, body %d bytes", hl, bl)
	}
	hdr := make([]byte, hl)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return Header{}, nil, err
	}
	var h Header
	if err := json.Unmarshal(hdr, &h); err != nil {
		return Header{}, nil, fmt.Errorf("bad frame header: %w", err)
	}
	var body []byte
	if bl > 0 {
		body = make([]byte, bl)
		if _, err := io.ReadFull(r, body); err != nil {
			return Header{}, nil, err
		}
	}
	return h, body, nil
}

// Hello is the first frame the agent sends.
type Hello struct {
	Proto   int    `json:"proto"`
	Version string `json:"version"`
	Arch    string `json:"arch"`
	Display string `json:"display"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Capture string `json:"capture"` // "x11" when it reads the screen itself, "scrot" otherwise
}

// ExecParams runs a program in the desktop. The request body is its stdin.
type ExecParams struct {
	Argv      []string `json:"argv"`
	Env       []string `json:"env,omitempty"` // extra KEY=VALUE pairs
	TimeoutMS int      `json:"timeout_ms,omitempty"`
}

// ExecResult describes a finished program. The response body is its stdout.
type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stderr   []byte `json:"stderr,omitempty"`
}

// Image formats.
const (
	FormatPNG  = "png"
	FormatJPEG = "jpeg"
)

// CaptureParams asks for one screenshot. The response body is the encoded image.
type CaptureParams struct {
	Format  string `json:"format"`
	Quality int    `json:"quality,omitempty"` // JPEG only, 1 to 100
}

// CaptureResult describes a captured image.
type CaptureResult struct {
	Format string `json:"format"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// StatsResult is the desktop's CPU and memory use, read from /proc inside it.
type StatsResult struct {
	CPUPercent    float64 `json:"cpu_percent"` // 100 is one busy core
	CPUs          int     `json:"cpus"`
	MemTotalBytes int64   `json:"mem_total_bytes"`
	MemUsedBytes  int64   `json:"mem_used_bytes"` // leaves out memory the host took back through the balloon
}

// StreamParams starts pushing screen frames. Frames that are identical to the last one
// are skipped, except that one is sent at least every KeepaliveMS.
type StreamParams struct {
	Format      string `json:"format"`
	Quality     int    `json:"quality,omitempty"`
	FPS         int    `json:"fps"`
	KeepaliveMS int    `json:"keepalive_ms,omitempty"`
}

// StreamResult names a started stream; its frames arrive as events with this ID.
type StreamResult struct {
	StreamID uint64 `json:"stream_id"`
}

// StreamStopParams stops a stream.
type StreamStopParams struct {
	StreamID uint64 `json:"stream_id"`
}

// FileParams names a file. For write_file the request body is the content.
type FileParams struct {
	Path string `json:"path"`
	Mode uint32 `json:"mode,omitempty"` // write_file only; 0 means 0644
}

// AuthParams authenticates a TCP connection to a listening agent.
type AuthParams struct {
	Token string `json:"token"`
}

// GuestPort is the TCP port a listening agent serves on inside the desktop.
const GuestPort = 7300
