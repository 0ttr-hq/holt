package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func buildTestArchive(t *testing.T, binaryPath string) ([]byte, string) {
	t.Helper()

	binBytes, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	hdr := &tar.Header{
		Name: "holt",
		Mode: 0o755,
		Size: int64(len(binBytes)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(binBytes); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip writer: %v", err)
	}

	archiveBytes := buf.Bytes()
	sum := sha256.Sum256(archiveBytes)
	return archiveBytes, hex.EncodeToString(sum[:])
}

func TestInstallScript(t *testing.T) {
	if (runtime.GOOS != "linux" && runtime.GOOS != "darwin") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skipf("install.sh targets linux/darwin amd64/arm64; skipping on %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	const testVersion = "0.9.9-test"
	archiveName := fmt.Sprintf("holt_%s_%s_%s.tar.gz", testVersion, runtime.GOOS, runtime.GOARCH)

	buildDir := t.TempDir()
	builtBin := filepath.Join(buildDir, "holt")
	ldflags := fmt.Sprintf(
		"-s -w -X main.Version=%s -X github.com/0ttr-hq/holt/internal/mcp.ServerVersion=%s",
		testVersion,
		testVersion,
	)
	buildCmd := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", builtBin, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build holt with ldflags failed: %v\n%s", err, string(out))
	}

	archiveBytes, validChecksum := buildTestArchive(t, builtBin)

	t.Run("valid checksum installs holt and injects version", func(t *testing.T) {
		checksums := fmt.Sprintf("%s  %s\n", validChecksum, archiveName)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/" + archiveName:
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(archiveBytes)
			case "/checksums.txt":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(checksums))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		installDir := t.TempDir()
		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = append(os.Environ(),
			"HOLT_VERSION=v"+testVersion,
			"HOLT_BASE_URL="+srv.URL,
			"HOLT_INSTALL_DIR="+installDir,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "holt "+testVersion) {
			t.Fatalf("expected output to contain %q, got:\n%s", "holt "+testVersion, string(out))
		}

		installedPath := filepath.Join(installDir, "holt")
		info, err := os.Stat(installedPath)
		if err != nil {
			t.Fatalf("expected installed binary at %s: %v", installedPath, err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected executable permissions on %s, got %o", installedPath, info.Mode().Perm())
		}

		verOut, err := exec.Command(installedPath, "version").CombinedOutput()
		if err != nil {
			t.Fatalf("installed holt version failed: %v\n%s", err, string(verOut))
		}
		if got := strings.TrimSpace(string(verOut)); got != "holt "+testVersion {
			t.Fatalf("installed holt version = %q, want %q", got, "holt "+testVersion)
		}

		mcpCmd := exec.Command(installedPath, "mcp")
		mcpCmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n")
		mcpOut, err := mcpCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("installed holt mcp initialize failed: %v\n%s", err, string(mcpOut))
		}
		var resp struct {
			Result struct {
				ServerInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"serverInfo"`
			} `json:"result"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(mcpOut), &resp); err != nil {
			t.Fatalf("decode mcp initialize response: %v\nraw: %s", err, string(mcpOut))
		}
		if resp.Result.ServerInfo.Name != "holt" || resp.Result.ServerInfo.Version != testVersion {
			t.Fatalf("mcp serverInfo = %+v, want name=holt version=%s", resp.Result.ServerInfo, testVersion)
		}
	})

	t.Run("tampered checksum fails and does not install binary", func(t *testing.T) {
		tamperedChecksum := strings.Repeat("0", 64)
		if tamperedChecksum == validChecksum {
			tamperedChecksum = strings.Repeat("1", 64)
		}
		checksums := fmt.Sprintf("%s  %s\n", tamperedChecksum, archiveName)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/" + archiveName:
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(archiveBytes)
			case "/checksums.txt":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte(checksums))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		installDir := t.TempDir()
		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = append(os.Environ(),
			"HOLT_VERSION=v"+testVersion,
			"HOLT_BASE_URL="+srv.URL,
			"HOLT_INSTALL_DIR="+installDir,
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected install.sh to fail on tampered checksum, but it succeeded:\n%s", string(out))
		}
		if !strings.Contains(strings.ToLower(string(out)), "checksum") {
			t.Fatalf("expected checksum error message, got:\n%s", string(out))
		}

		installedPath := filepath.Join(installDir, "holt")
		if _, statErr := os.Stat(installedPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected binary not to be installed on checksum mismatch, stat err = %v", statErr)
		}
	})

	t.Run("file base URL installs with valid checksum", func(t *testing.T) {
		distDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(distDir, archiveName), archiveBytes, 0o644); err != nil {
			t.Fatalf("write dist archive: %v", err)
		}
		checksums := fmt.Sprintf("%s  %s\n", validChecksum, archiveName)
		if err := os.WriteFile(filepath.Join(distDir, "checksums.txt"), []byte(checksums), 0o644); err != nil {
			t.Fatalf("write dist checksums: %v", err)
		}

		installDir := t.TempDir()
		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = append(os.Environ(),
			"HOLT_VERSION="+testVersion,
			"HOLT_BASE_URL=file://"+distDir,
			"HOLT_INSTALL_DIR="+installDir,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh with file:// base URL failed: %v\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "holt "+testVersion) {
			t.Fatalf("expected output to contain %q, got:\n%s", "holt "+testVersion, string(out))
		}
	})
}
