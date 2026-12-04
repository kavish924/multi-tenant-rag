//go:build linux

package extract

import (
	"runtime/debug"
	"syscall"
)

// applyLimits restricts the helper process itself before it parses
// anything: writable private memory (heap), CPU seconds (SIGXCPU then
// SIGKILL), open files, and no file writes at all (SIGXFSZ).
//
// Memory is capped with RLIMIT_DATA, not RLIMIT_AS: the Go runtime reserves
// far more address space than it uses, so an address-space cap makes the
// helper fail at start-up ("cannot allocate memory"). RLIMIT_DATA (Linux
// 4.7+) counts writable private mappings, which is where the heap lives.
// The race detector maps a large shadow region, so under -race the memory
// cap is left to the parent's caps and the soft limit.
func applyLimits(memBytes, cpuSeconds uint64) error {
	if memBytes > 0 {
		// Soft limit first so the GC works hard before the hard wall.
		debug.SetMemoryLimit(int64(memBytes / 4 * 3)) //nolint:gosec // bounded config value
		if !raceEnabled {
			if err := syscall.Setrlimit(syscall.RLIMIT_DATA, &syscall.Rlimit{Cur: memBytes, Max: memBytes}); err != nil {
				return err
			}
		}
	}
	if cpuSeconds > 0 {
		if err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds + 1}); err != nil {
			return err
		}
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 32, Max: 32}); err != nil {
		return err
	}
	return syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: 0})
}
