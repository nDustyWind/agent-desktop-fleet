package agent

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestExecReturnsWhenABackgroundChildKeepsOutputOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	start := time.Now()
	out, _, code, err := runProcess(context.Background(), []string{"sh", "-c", "echo hi; sleep 30 &"}, nil, nil)
	if err != nil || code != 0 || strings.TrimSpace(string(out)) != "hi" {
		t.Fatalf("got %q, %d, %v", out, code, err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s: the exec waited for the background child", el)
	}
}
