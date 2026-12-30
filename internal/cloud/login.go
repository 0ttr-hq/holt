package cloud

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultLoginTimeout is the default timeout for holt login browser callbacks.
	DefaultLoginTimeout = 2 * time.Minute

	// CallbackSuccessHTML is returned with HTTP 200 after a valid login callback.
	CallbackSuccessHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Holt CLI Login Complete</title>
<style>
body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; margin: 3rem auto; max-width: 32rem; padding: 0 1.25rem; color: #111827; line-height: 1.5; }
h1 { font-size: 1.5rem; margin-bottom: 0.75rem; }
p { color: #374151; }
</style>
</head>
<body>
<h1>Authentication succeeded</h1>
<p>Your Holt CLI session is now authorized. You can close this window and return to your terminal.</p>
</body>
</html>
`
)

// BrowserOpener opens a login URL in the user's web browser.
type BrowserOpener func(targetURL string) error

// DefaultOpenBrowser launches the system default browser for targetURL.
func DefaultOpenBrowser(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	return cmd.Start()
}

// LoginOptions configures holt login execution.
type LoginOptions struct {
	CloudURL        string
	CredentialsFile string
	Token           string
	NoBrowser       bool
	Timeout         time.Duration
	HTTPClient      *http.Client
	OpenBrowser     BrowserOpener
	StatusWriter    io.Writer
}

// LoginResult is the structured output of holt login. It intentionally omits
// the bearer token so the raw secret is never printed to stdout or stderr.
type LoginResult struct {
	Authenticated   bool   `json:"authenticated"`
	CloudURL        string `json:"cloud_url"`
	CredentialsFile string `json:"credentials_file"`
	Email           string `json:"email,omitempty"`
	Plan            string `json:"plan,omitempty"`
	UpdatedAt       string `json:"updated_at"`
}

// FormatText writes a concise human-readable login summary without printing the token.
func (r LoginResult) FormatText(w io.Writer) {
	fmt.Fprintf(w, "Authenticated with Holt Cloud (%s)\n", r.CloudURL)
	if r.Email != "" {
		fmt.Fprintf(w, "Account: %s\n", r.Email)
	}
	if r.Plan != "" {
		fmt.Fprintf(w, "Plan: %s\n", r.Plan)
	}
	fmt.Fprintf(w, "Credentials saved: %s\n", r.CredentialsFile)
}

// FormatJSON writes the login result as indented JSON without printing the token.
func (r LoginResult) FormatJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}

type callbackPayload struct {
	State string `json:"state"`
	Token string `json:"token"`
	Email string `json:"email"`
	Plan  string `json:"plan"`
}

func generateStateHex() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate login state: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func extractCallbackPayload(r *http.Request) (callbackPayload, error) {
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		return callbackPayload{
			State: strings.TrimSpace(q.Get("state")),
			Token: strings.TrimSpace(q.Get("token")),
			Email: strings.TrimSpace(q.Get("email")),
			Plan:  strings.TrimSpace(q.Get("plan")),
		}, nil
	case http.MethodPost:
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if strings.HasPrefix(ct, "application/json") {
			limited := io.LimitReader(r.Body, 1<<20)
			raw, err := io.ReadAll(limited)
			if err != nil {
				return callbackPayload{}, fmt.Errorf("read callback body: %w", err)
			}
			var p callbackPayload
			if err := json.Unmarshal(raw, &p); err != nil {
				return callbackPayload{}, fmt.Errorf("invalid callback JSON: %w", err)
			}
			p.State = strings.TrimSpace(p.State)
			p.Token = strings.TrimSpace(p.Token)
			p.Email = strings.TrimSpace(p.Email)
			p.Plan = strings.TrimSpace(p.Plan)
			return p, nil
		}
		if err := r.ParseForm(); err != nil {
			return callbackPayload{}, fmt.Errorf("parse callback form: %w", err)
		}
		getField := func(name string) string {
			if v := strings.TrimSpace(r.PostFormValue(name)); v != "" {
				return v
			}
			return strings.TrimSpace(r.FormValue(name))
		}
		return callbackPayload{
			State: getField("state"),
			Token: getField("token"),
			Email: getField("email"),
			Plan:  getField("plan"),
		}, nil
	default:
		return callbackPayload{}, errors.New("method not allowed")
	}
}

// VerifyToken checks whether token is accepted by cloudURL via
// GET <cloud_url>/memories/index?limit=1.
func VerifyToken(ctx context.Context, client *http.Client, cloudURL, token string) error {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	verifyURL := strings.TrimRight(cloudURL, "/") + "/memories/index?limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verifyURL, nil)
	if err != nil {
		return fmt.Errorf("create verification request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("verify credentials against %s: %w", cloudURL, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("authentication rejected by %s (HTTP %d): invalid or unauthorized token", cloudURL, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg != "" {
			return fmt.Errorf("credential verification failed at %s (HTTP %d): %s", cloudURL, resp.StatusCode, msg)
		}
		return fmt.Errorf("credential verification failed at %s (HTTP %d)", cloudURL, resp.StatusCode)
	}
	return nil
}

// Login authenticates with Holt Cloud either via a supplied bearer token or a
// local loopback browser callback, verifies the token against the cloud API,
// and saves credentials atomically with mode 0600.
func Login(ctx context.Context, opts LoginOptions) (LoginResult, error) {
	cloudURL, err := ResolveLoginCloudURL(opts.CloudURL)
	if err != nil {
		return LoginResult{}, err
	}
	credsPath := ResolveCredentialsPath(opts.CredentialsFile)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultLoginTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	token := strings.TrimSpace(opts.Token)
	var email, plan string

	if token == "" {
		cb, err := waitForBrowserCallback(runCtx, cloudURL, opts)
		if err != nil {
			return LoginResult{}, err
		}
		token = cb.Token
		email = cb.Email
		plan = cb.Plan
	}

	if err := VerifyToken(runCtx, client, cloudURL, token); err != nil {
		return LoginResult{}, err
	}

	updatedAt := time.Now().UTC().Format(time.RFC3339)
	savedPath, err := SaveCredentials(credsPath, Credentials{
		CloudURL:  cloudURL,
		Token:     token,
		Email:     email,
		Plan:      plan,
		UpdatedAt: updatedAt,
	})
	if err != nil {
		return LoginResult{}, fmt.Errorf("save credentials: %w", err)
	}

	return LoginResult{
		Authenticated:   true,
		CloudURL:        cloudURL,
		CredentialsFile: savedPath,
		Email:           email,
		Plan:            plan,
		UpdatedAt:       updatedAt,
	}, nil
}

func waitForBrowserCallback(ctx context.Context, cloudURL string, opts LoginOptions) (callbackPayload, error) {
	state, err := generateStateHex()
	if err != nil {
		return callbackPayload{}, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return callbackPayload{}, fmt.Errorf("listen on loopback callback address: %w", err)
	}
	defer ln.Close()

	callbackURL := fmt.Sprintf("http://%s/callback", ln.Addr().String())
	authURL := fmt.Sprintf(
		"%s/cli/login?callback=%s&state=%s",
		cloudURL,
		url.QueryEscape(callbackURL),
		url.QueryEscape(state),
	)

	resultCh := make(chan callbackPayload, 1)
	var acceptOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, "method not allowed\n")
			return
		}

		payload, err := extractCallbackPayload(r)
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, err.Error()+"\n")
			return
		}

		if subtle.ConstantTimeCompare([]byte(payload.State), []byte(state)) != 1 {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "invalid state parameter\n")
			return
		}

		if strings.TrimSpace(payload.Token) == "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "missing token parameter\n")
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, CallbackSuccessHTML)

		acceptOnce.Do(func() {
			resultCh <- payload
		})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErrCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
		}
		close(serveErrCh)
	}()

	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	statusW := opts.StatusWriter
	if statusW == nil {
		statusW = io.Discard
	}
	fmt.Fprintf(statusW, "Open this URL to authenticate with Holt Cloud:\n%s\n", authURL)

	if !opts.NoBrowser {
		opener := opts.OpenBrowser
		if opener == nil {
			opener = DefaultOpenBrowser
		}
		if err := opener(authURL); err != nil {
			fmt.Fprintf(statusW, "Could not open browser automatically (%v). Open the URL above in your browser.\n", err)
		}
	}

	select {
	case cb := <-resultCh:
		return cb, nil
	case err := <-serveErrCh:
		if err != nil {
			return callbackPayload{}, fmt.Errorf("callback server failed: %w", err)
		}
		return callbackPayload{}, errors.New("callback server stopped before receiving credentials")
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return callbackPayload{}, errors.New("timed out waiting for browser authentication callback")
		}
		return callbackPayload{}, fmt.Errorf("login cancelled: %w", ctx.Err())
	}
}
