//go:build windows

package host

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
)

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

// Read returns the current host stats. Windows has no load average, so Load1 is the number
// of busy cores since the previous call (the first call samples for a moment), which reads
// the same way: 2.0 means two cores' worth of work.
func Read() (Stats, error) {
	ms := memoryStatusEx{length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, err := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r == 0 {
		return Stats{}, fmt.Errorf("GlobalMemoryStatusEx: %w", err)
	}
	cpus := runtime.NumCPU()
	return Stats{
		TotalMemBytes:     int64(ms.totalPhys),
		AvailableMemBytes: int64(ms.availPhys),
		CPUs:              cpus,
		Load1:             busyCores(cpus),
	}, nil
}

type cpuTimes struct {
	at                time.Time
	idle, kernel, usr uint64
}

var (
	cpuMu   sync.Mutex
	cpuLast *cpuTimes
)

func systemTimes() (cpuTimes, bool) {
	var idle, kernel, usr windows.Filetime
	r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&usr)))
	if r == 0 {
		return cpuTimes{}, false
	}
	ft := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return cpuTimes{at: time.Now(), idle: ft(idle), kernel: ft(kernel), usr: ft(usr)}, true
}

// busyCores compares system CPU times with the previous call. Kernel time includes idle time.
func busyCores(cpus int) float64 {
	cpuMu.Lock()
	defer cpuMu.Unlock()
	prev := cpuLast
	if prev == nil || time.Since(prev.at) > time.Minute {
		first, ok := systemTimes()
		if !ok {
			return 0
		}
		prev = &first
		time.Sleep(100 * time.Millisecond)
	}
	cur, ok := systemTimes()
	if !ok {
		return 0
	}
	cpuLast = &cur
	total := (cur.kernel - prev.kernel) + (cur.usr - prev.usr)
	if total == 0 {
		return 0
	}
	busy := total - (cur.idle - prev.idle)
	return float64(busy) / float64(total) * float64(cpus)
}
