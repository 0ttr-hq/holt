//go:build linux

package main

import (
	"os"
	"syscall"
)

// readPeakRSSBytes returns the current process peak resident set size in bytes.
// On Linux, syscall.Rusage.Maxrss is reported in KiB and /proc/self/status
// VmHWM is reported in kB. Both are checked and the larger value is returned.
func readPeakRSSBytes() int64 {
	var peak int64
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil && ru.Maxrss > 0 {
		peak = int64(ru.Maxrss) * 1024
	}
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		if hwm := parseLinuxVmHWMBytes(string(raw)); hwm > peak {
			peak = hwm
		}
	}
	return peak
}
