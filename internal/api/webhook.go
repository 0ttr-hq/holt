package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultWebhookTimeout     = 5 * time.Second
	defaultWebhookConcurrency = 16
)

// WebhookEvent is the JSON payload POSTed on memory create, update, and delete.
type WebhookEvent struct {
	Event         string `json:"event"`
	MemoryID      string `json:"memory_id"`
	Title         string `json:"title"`
	Bucket        string `json:"bucket"`
	Scope         string `json:"scope,omitempty"`
	Caller        string `json:"caller,omitempty"`
	BeforeTitle   string `json:"before_title,omitempty"`
	BeforeContent string `json:"before_content,omitempty"`
	Deduplicated  bool   `json:"deduplicated,omitempty"`
	Timestamp     string `json:"timestamp"`
}

// webhookDispatcher delivers webhook events asynchronously without blocking API responses.
type webhookDispatcher struct {
	url     string
	client  *http.Client
	timeout time.Duration
	logger  *slog.Logger
	sem     chan struct{}
	wg      sync.WaitGroup
}

func newWebhookDispatcher(rawURL string, client *http.Client, logger *slog.Logger) *webhookDispatcher {
	cleanURL := strings.TrimSpace(rawURL)
	if cleanURL == "" {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if client == nil {
		client = &http.Client{Timeout: defaultWebhookTimeout}
	}
	timeout := client.Timeout
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	return &webhookDispatcher{
		url:     cleanURL,
		client:  client,
		timeout: timeout,
		logger:  logger,
		sem:     make(chan struct{}, defaultWebhookConcurrency),
	}
}

func (d *webhookDispatcher) Emit(evt WebhookEvent) {
	if d == nil || d.url == "" {
		return
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		d.logger.Warn("failed to marshal webhook event", "event", evt.Event, "memory_id", evt.MemoryID, "err", err)
		return
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.sem <- struct{}{}
		defer func() { <-d.sem }()

		ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(payload))
		if err != nil {
			d.logger.Warn("failed to build webhook request", "url", d.url, "event", evt.Event, "err", err)
			return
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")

		resp, err := d.client.Do(req)
		if err != nil {
			d.logger.Warn("webhook delivery failed", "url", d.url, "event", evt.Event, "memory_id", evt.MemoryID, "err", err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			d.logger.Warn("webhook endpoint returned non-2xx", "url", d.url, "status", resp.StatusCode, "event", evt.Event, "memory_id", evt.MemoryID)
		}
	}()
}

func (d *webhookDispatcher) Wait(ctx context.Context) error {
	if d == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
