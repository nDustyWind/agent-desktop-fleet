//go:build windows

package host

import "testing"

func TestReadOnWindows(t *testing.T) {
	s, err := Read()
	if err != nil {
		t.Fatal(err)
	}
	if s.TotalMemBytes <= 0 || s.AvailableMemBytes <= 0 || s.AvailableMemBytes > s.TotalMemBytes || s.CPUs <= 0 {
		t.Fatalf("implausible stats %+v", s)
	}
	if s.Load1 < 0 || s.Load1 > float64(s.CPUs) {
		t.Fatalf("busy cores %.2f outside 0 to %d", s.Load1, s.CPUs)
	}
}
