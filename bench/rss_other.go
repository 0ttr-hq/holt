//go:build !linux && !darwin

package main

// readPeakRSSBytes returns 0 on platforms where process peak RSS via getrusage
// is not implemented.
func readPeakRSSBytes() int64 {
	return 0
}
