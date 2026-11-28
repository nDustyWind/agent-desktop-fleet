package smolvm

import "testing"

func TestKnownIssue(t *testing.T) {
	for _, c := range []struct {
		version, goos string
		issue         bool
	}{
		{"smolvm 1.37.7", "windows", true},
		{"1.37.0", "windows", true},
		{"smolvm 1.37.7", "darwin", false},
		{"smolvm 1.35.4", "windows", false},
		{"smolvm 1.37.8", "windows", false},
		{"smolvm 1.38.0", "windows", false},
		{"garbage", "windows", false},
	} {
		if got := KnownIssue(c.version, c.goos) != ""; got != c.issue {
			t.Errorf("KnownIssue(%q, %q): issue %v, want %v", c.version, c.goos, got, c.issue)
		}
	}
}
