package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
)

// cpuSample is the cumulative CPU time from /proc/stat.
type cpuSample struct {
	at          time.Time
	busy, total uint64
	cpus        int
}

func readCPU(proc string) (cpuSample, error) {
	data, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return cpuSample{}, err
	}
	s := cpuSample{at: time.Now()}
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		switch {
		case fields[0] == "cpu":
			found = true
			for i, f := range fields[1:] {
				n, err := strconv.ParseUint(f, 10, 64)
				if err != nil {
					continue
				}
				// guest and guest_nice (fields 9 and 10) are already counted in user and nice.
				if i >= 8 {
					break
				}
				s.total += n
				if i != 3 && i != 4 { // idle and iowait
					s.busy += n
				}
			}
		case strings.HasPrefix(fields[0], "cpu"):
			s.cpus++
		}
	}
	if !found {
		return cpuSample{}, errors.New("/proc/stat has no cpu line")
	}
	if s.cpus == 0 {
		s.cpus = 1
	}
	return s, nil
}

// cpuWindow is the shortest time between two samples; a first call waits this long.
const cpuWindow = 250 * time.Millisecond

// cpuPercent returns CPU use since the previous call, where 100 is one busy core.
func (s *server) cpuPercent(ctx context.Context) (float64, int, error) {
	s.cpuMu.Lock()
	defer s.cpuMu.Unlock()
	prev := s.cpuPrev
	if prev == nil || time.Since(prev.at) > time.Minute {
		first, err := readCPU(s.opts.ProcDir)
		if err != nil {
			return 0, 0, err
		}
		prev = &first
	}
	if wait := cpuWindow - time.Since(prev.at); wait > 0 {
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(wait):
		}
	}
	cur, err := readCPU(s.opts.ProcDir)
	if err != nil {
		return 0, 0, err
	}
	s.cpuPrev = &cur
	if cur.total <= prev.total {
		return 0, cur.cpus, nil
	}
	share := float64(cur.busy-prev.busy) / float64(cur.total-prev.total)
	return share * float64(cur.cpus) * 100, cur.cpus, nil
}

func (s *server) stats(ctx context.Context) (agentproto.StatsResult, error) {
	pct, cpus, err := s.cpuPercent(ctx)
	if err != nil {
		return agentproto.StatsResult{}, err
	}
	total, used, err := readMemory(s.opts.ProcDir)
	if err != nil {
		return agentproto.StatsResult{}, err
	}
	return agentproto.StatsResult{CPUPercent: pct, CPUs: cpus, MemTotalBytes: total, MemUsedBytes: used}, nil
}

// readMemory reads total and used memory from /proc/meminfo. Used leaves out pages the host
// took back through the balloon, which the guest otherwise counts as used.
func readMemory(proc string) (total, used int64, err error) {
	data, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return 0, 0, err
	}
	kib := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			kib[key] = n
		}
	}
	t, okT := kib["MemTotal"]
	a, okA := kib["MemAvailable"]
	if !okT || !okA {
		return 0, 0, fmt.Errorf("meminfo: missing MemTotal or MemAvailable")
	}
	u := t - a - kib["Balloon"]
	if u < 0 {
		u = 0
	}
	return t * 1024, u * 1024, nil
}
