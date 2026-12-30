//go:build darwin

package main

import "syscall"

// readPeakRSSBytes returns the current process peak resident set size in bytes.
// On macOS (Darwin), syscall.Rusage.Maxrss is reported directly in bytes.
func readPeakRSSBytes() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err == nil && ru.Maxrss > 0 {
		return int64(ru.Maxrss)
	}
	return 0
}
