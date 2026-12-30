// Package cloud implements Holt Cloud authentication (holt login), local
// SQLite-to-Cloud migration (holt sync), credentials storage, and free-tier
// quota error formatting.
package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/0ttr-hq/holt/internal/telemetry"
)

const (
	// DefaultCloudURL is the default Holt Cloud API base URL.
	DefaultCloudURL = "https://holt-cloud.0ttr.com"

	// DefaultUpgradeURL is the default Holt Cloud billing and upgrade URL.
	DefaultUpgradeURL = "https://holt-cloud.0ttr.com/dashboard/billing"

	// EnvCloudURL overrides the default Holt Cloud base URL.
	EnvCloudURL = "HOLT_CLOUD_URL"

	// EnvCloudToken provides a bearer token for Holt Cloud requests.
	EnvCloudToken = "HOLT_CLOUD_TOKEN"

	// EnvCredentialsFile overrides the default local credentials JSON path.
	EnvCredentialsFile = "HOLT_CREDENTIALS_FILE"

	// ExitCodeQuotaExceeded is the CLI exit code returned when Holt Cloud
	// rejects a sync request due to a plan or quota limit.
	ExitCodeQuotaExceeded = 3
)

// Credentials represents the on-disk JSON schema saved by holt login.
type Credentials struct {
	CloudURL  string `json:"cloud_url"`
	Token     string `json:"token"`
	Email     string `json:"email,omitempty"`
	Plan      string `json:"plan,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

// DefaultCredentialsPath returns the default local credentials JSON path
// (~/.holt/credentials.json).
func DefaultCredentialsPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".holt", "credentials.json")
	}
	return filepath.Join(home, ".holt", "credentials.json")
}

// ResolveCredentialsPath resolves the credentials file path, preferring
// flagPath, then HOLT_CREDENTIALS_FILE, then DefaultCredentialsPath.
func ResolveCredentialsPath(flagPath string) string {
	if trimmed := strings.TrimSpace(flagPath); trimmed != "" {
		return telemetry.ExpandHome(trimmed)
	}
	if envPath := strings.TrimSpace(os.Getenv(EnvCredentialsFile)); envPath != "" {
		return telemetry.ExpandHome(envPath)
	}
	return DefaultCredentialsPath()
}

// NormalizeCloudURL trims whitespace and trailing slashes and validates that
// raw is an http or https URL with a host.
func NormalizeCloudURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = DefaultCloudURL
	}
	trimmed = strings.TrimRight(trimmed, "/")

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid cloud URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid cloud URL %q: scheme must be http or https", raw)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("invalid cloud URL %q: missing host", raw)
	}
	return trimmed, nil
}

// ResolveLoginCloudURL resolves the Holt Cloud URL for holt login:
// --cloud-url flag, then HOLT_CLOUD_URL, then DefaultCloudURL.
func ResolveLoginCloudURL(flagURL string) (string, error) {
	raw := strings.TrimSpace(flagURL)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(EnvCloudURL))
	}
	if raw == "" {
		raw = DefaultCloudURL
	}
	return NormalizeCloudURL(raw)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// UpgradeURLForCloud returns the upgrade URL to display for quota errors.
// An explicit server-provided upgrade URL always wins. Otherwise, the default
// Holt Cloud URL (or loopback test servers) resolves to DefaultUpgradeURL, and
// custom remote cloud URLs resolve to <cloud_url>/dashboard/billing.
func UpgradeURLForCloud(cloudURL, explicitUpgradeURL string) string {
	if trimmed := strings.TrimSpace(explicitUpgradeURL); trimmed != "" {
		return trimmed
	}
	norm, err := NormalizeCloudURL(cloudURL)
	if err != nil {
		return DefaultUpgradeURL
	}
	u, err := url.Parse(norm)
	if err != nil {
		return DefaultUpgradeURL
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "holt-cloud.0ttr.com" || isLoopbackHost(host) {
		return DefaultUpgradeURL
	}
	return norm + "/dashboard/billing"
}

// LoadCredentials reads and decodes credentials from path. If the file does
// not exist, os.ErrNotExist is returned.
func LoadCredentials(path string) (Credentials, error) {
	resolved := ResolveCredentialsPath(path)
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return Credentials{}, fmt.Errorf("decode credentials file: %w", err)
	}
	creds.CloudURL = strings.TrimRight(strings.TrimSpace(creds.CloudURL), "/")
	creds.Token = strings.TrimSpace(creds.Token)
	creds.Email = strings.TrimSpace(creds.Email)
	creds.Plan = strings.TrimSpace(creds.Plan)
	creds.UpdatedAt = strings.TrimSpace(creds.UpdatedAt)
	return creds, nil
}

// SaveCredentials atomically writes creds to path with file mode 0600 inside a
// parent directory created with mode 0700.
func SaveCredentials(path string, creds Credentials) (string, error) {
	resolved := ResolveCredentialsPath(path)
	if strings.TrimSpace(resolved) == "" {
		return "", errors.New("credentials file path is empty")
	}

	normURL, err := NormalizeCloudURL(creds.CloudURL)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(creds.Token)
	if token == "" {
		return "", errors.New("credentials token must not be empty")
	}

	creds.CloudURL = normURL
	creds.Token = token
	creds.Email = strings.TrimSpace(creds.Email)
	creds.Plan = strings.TrimSpace(creds.Plan)
	if strings.TrimSpace(creds.UpdatedAt) == "" {
		creds.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}

	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create credentials directory: %w", err)
	}

	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create credentials temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod credentials temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write credentials temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync credentials temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close credentials temp file: %w", err)
	}
	if err := os.Rename(tmpPath, resolved); err != nil {
		return "", fmt.Errorf("rename credentials file: %w", err)
	}
	cleanup = false
	return resolved, nil
}
