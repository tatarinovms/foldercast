// Package kuma pushes service status to an Uptime Kuma Push monitor.
package kuma

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// StateFunc returns the current push status ("up"/"down") and message.
type StateFunc func() (status, msg string)

// Pusher periodically calls the configured Uptime Kuma push URL.
type Pusher struct {
	pushURL  string
	interval time.Duration
	timeout  time.Duration
	client   *http.Client
	logger   *slog.Logger
	state    StateFunc

	lastPingMs int64
}

// New creates a Pusher. Run must be invoked in its own goroutine; callers must
// not start it when the monitor is disabled or pushURL is empty.
func New(pushURL string, interval, timeout time.Duration, state StateFunc, logger *slog.Logger) *Pusher {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Pusher{
		pushURL:  pushURL,
		interval: interval,
		timeout:  timeout,
		client: &http.Client{
			Timeout: timeout,
			// The push URL contains a secret. Do not send it as a Referer
			// or follow a destination selected by a redirect response.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		logger: logger,
		state:  state,
	}
}

// BuildURL merges status, msg and ping query parameters into pushURL while
// preserving any other existing query parameters.
func BuildURL(pushURL, status, msg string, pingMs int64) (string, error) {
	u, err := url.Parse(pushURL)
	if err != nil {
		return "", errors.New("invalid push_url") // url.Parse errors can contain the token
	}
	if u.Scheme == "" || u.Host == "" {
		return "", errors.New("push_url must be an absolute http(s) URL")
	}
	q := u.Query()
	q.Set("status", status)
	q.Set("msg", msg)
	q.Set("ping", strconv.FormatInt(pingMs, 10))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Run pushes immediately and then every interval until ctx is cancelled.
func (p *Pusher) Run(ctx context.Context) {
	p.push(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.push(ctx)
		}
	}
}

func (p *Pusher) push(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	status, msg := p.state()
	target, err := BuildURL(p.pushURL, status, msg, p.lastPingMs)
	if err != nil {
		p.logger.Warn("kuma: invalid push_url", "error", err)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		p.logger.Warn("kuma: cannot build request")
		return
	}
	started := time.Now()
	resp, err := p.client.Do(req)
	elapsed := time.Since(started)
	if err != nil {
		if ctx.Err() == nil {
			// Nested HTTP/redirect errors can include the token even after
			// removing the outer url.Error URL. Don't log the error text.
			p.logger.Warn("kuma: push failed", "timeout", reqCtx.Err() == context.DeadlineExceeded)
		}
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	p.lastPingMs = elapsed.Milliseconds()
	if resp.StatusCode >= 300 {
		p.logger.Warn("kuma: push returned HTTP error", "status", resp.StatusCode)
		return
	}
	// Uptime Kuma returns {"ok":true} on success and {"ok":false,"msg":...}
	// when the monitor is missing or the payload was rejected.
	var result struct {
		OK *bool `json:"ok"`
	}
	if json.Unmarshal(body, &result) == nil && result.OK != nil && !*result.OK {
		p.logger.Warn("kuma: push rejected by server", "status", resp.StatusCode)
	}
}

// LastPingMs returns the duration of the last push request in milliseconds.
func (p *Pusher) LastPingMs() int64 { return p.lastPingMs }
