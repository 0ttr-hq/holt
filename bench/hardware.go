package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// HardwareInfo captures sanitized hardware and build metadata for a benchmark run.
// It intentionally excludes hostnames, usernames, and filesystem paths.
type HardwareInfo struct {
	OS           string  `json:"os"`
	Arch         string  `json:"arch"`
	CPUModel     string  `json:"cpu_model"`
	CPUCores     int     `json:"cpu_cores"`
	RAMBytes     int64   `json:"ram_bytes"`
	RAMGiB       float64 `json:"ram_gib"`
	GoVersion    string  `json:"go_version"`
	HoltVersion  string  `json:"holt_version"`
	GitCommit    string  `json:"git_commit"`
	TimestampUTC string  `json:"timestamp_utc"`
}

// collectHardwareInfo gathers local hardware and runtime metadata without
// querying hostnames, user accounts, or environment paths.
func collectHardwareInfo(repoRoot, holtVersion string) HardwareInfo {
	ramBytes := detectRAMBytes()
	ramGiB := 0.0
	if ramBytes > 0 {
		ramGiB = round2(float64(ramBytes) / (1024 * 1024 * 1024))
	}

	version := strings.TrimSpace(holtVersion)
	if version == "" {
		version = "unknown"
	}

	return HardwareInfo{
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		CPUModel:     detectCPUModel(),
		CPUCores:     runtime.NumCPU(),
		RAMBytes:     ramBytes,
		RAMGiB:       ramGiB,
		GoVersion:    runtime.Version(),
		HoltVersion:  version,
		GitCommit:    detectGitCommit(repoRoot),
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
	}
}

func detectCPUModel() string {
	switch runtime.GOOS {
	case "linux":
		raw, err := os.ReadFile("/proc/cpuinfo")
		if err != nil {
			return "unknown"
		}
		return parseLinuxCPUModel(string(raw))
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
		if err != nil {
			return "unknown"
		}
		trimmed := strings.TrimSpace(string(out))
		if trimmed == "" {
			return "unknown"
		}
		return trimmed
	default:
		return "unknown"
	}
}

func parseLinuxCPUModel(content string) string {
	fallbacks := []string{"model name", "Hardware", "Processor"}
	for _, key := range fallbacks {
		for _, line := range strings.Split(content, "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			if strings.TrimSpace(k) == key {
				model := strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
				if model != "" {
					return model
				}
			}
		}
	}
	return "unknown"
}

func detectRAMBytes() int64 {
	switch runtime.GOOS {
	case "linux":
		raw, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		return parseLinuxMemTotalBytes(string(raw))
	case "darwin":
		out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return 0
		}
		val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if err != nil || val < 0 {
			return 0
		}
		return val
	default:
		return 0
	}
}

func parseLinuxMemTotalBytes(content string) int64 {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "MemTotal:"))
		if len(fields) == 0 {
			return 0
		}
		val, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || val <= 0 {
			return 0
		}
		if len(fields) >= 2 && strings.EqualFold(fields[1], "kB") {
			return val * 1024
		}
		return val
	}
	return 0
}

func parseLinuxVmHWMBytes(content string) int64 {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "VmHWM:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "VmHWM:"))
		if len(fields) == 0 {
			return 0
		}
		val, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || val <= 0 {
			return 0
		}
		if len(fields) >= 2 && strings.EqualFold(fields[1], "kB") {
			return val * 1024
		}
		return val
	}
	return 0
}

func detectGitCommit(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	if repoRoot != "" {
		cmd.Dir = repoRoot
	}
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "unknown"
	}
	return sha
}
