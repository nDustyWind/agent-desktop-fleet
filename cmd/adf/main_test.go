package main

import (
	"errors"
	"testing"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/runner"
)

func TestExitCodeErrorUnwraps(t *testing.T) {
	inner := &runner.ExitError{Name: "sh", Code: 4}
	var err error = &exitCodeError{code: 4, err: inner}
	var ec *exitCodeError
	if !errors.As(err, &ec) || ec.code != 4 || !errors.Is(err, error(inner)) {
		t.Fatalf("exitCodeError does not carry the code: %v", err)
	}
}
