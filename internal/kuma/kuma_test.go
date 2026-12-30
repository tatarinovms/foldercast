package kuma

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildURL(t *testing.T) {
	got, err := BuildURL("https://kuma.example/api/push/AbCd?status=up&msg=OK&ping=&token=x", "up", "streaming", 42)
	if err != nil {
		t.Fatalf("BuildURL: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse result: %v", err)
	}
	q := u.Query()
	if q.Get("status") != "up" || q.Get("msg") != "streaming" || q.Get("ping") != "42" {
		t.Errorf("query = %v", q)
	}
	if q.Get("token") != "x" {
		t.Errorf("existing query parameter lost: %v", q)
	}
	if !strings.Contains(u.Path, "/api/push/AbCd") {
		t.Errorf("path changed: %s", u.Path)
	}
}

func TestBuildURLErrors(t *testing.T) {
	for _, bad := range []string{"", "not a url", "/api/push/abc", "://bad"} {
		if _, err := BuildURL(bad, "up", "streaming", 0); err == nil {
			t.Errorf("BuildURL(%q) expected error", bad)
		}
	}
}

func TestPusherSendsStates(t *testing.T) {
	type req struct {
		status, msg, ping string
	}
	reqs := make(chan req, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs <- req{r.URL.Query().Get("status"), r.URL.Query().Get("msg"), r.URL.Query().Get("ping")}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	var mu sync.Mutex
	calls := 0
	states := [][2]string{{"up", "streaming"}, {"up", "fallback"}, {"down", "ffmpeg_restart_failed"}}
	state := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		s := states[calls%len(states)]
		calls++
		return s[0], s[1]
	}
	p := New(srv.URL+"/api/push/token?status=ok", 30*time.Millisecond, time.Second, state, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	var got []req
	for len(got) < 3 {
		select {
		case r := <-reqs:
			got = append(got, r)
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("timeout waiting for pushes, got %v", got)
		}
	}
	cancel()
	<-done

	if got[0].status != "up" || got[0].msg != "streaming" {
		t.Errorf("first push = %+v", got[0])
	}
	if got[1].status != "up" || got[1].msg != "fallback" {
		t.Errorf("second push = %+v", got[1])
	}
	if got[2].status != "down" || got[2].msg != "ffmpeg_restart_failed" {
		t.Errorf("third push = %+v", got[2])
	}
	for i, r := range got {
		if r.ping == "" {
			t.Errorf("push %d has empty ping", i)
		}
	}
}

func TestPusherUnreachableOnlyWarns(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	// Server that always fails.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	state := func() (string, string) { return "up", "streaming" }
	p := New(srv.URL+"/push/secret-token", 20*time.Millisecond, 100*time.Millisecond, state, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	p.Run(ctx)
	if !strings.Contains(logBuf.String(), "HTTP error") {
		t.Errorf("expected HTTP error warning, got: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "secret-token") {
		t.Errorf("push token leaked into logs: %s", logBuf.String())
	}

	// Unreachable server: connection refused, warning only, no URL leak.
	logBuf.Reset()
	srv.Close()
	p2 := New("http://127.0.0.1:1/push/secret-token", time.Hour, 200*time.Millisecond, state, logger)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	p2.Run(ctx2)
	if !strings.Contains(logBuf.String(), "push failed") {
		t.Errorf("expected push failed warning, got: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "secret-token") {
		t.Errorf("push token leaked into logs: %s", logBuf.String())
	}
}

func TestPusherDoesNotLogTokenFromMalformedURLOrRedirect(t *testing.T) {
	const token = "fixture-kuma-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/api/push/"+token+"%xx")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	p := New(srv.URL+"/api/push/"+token+"%xx", time.Minute, time.Second, func() (string, string) { return "up", "streaming" }, logger)
	p.push(context.Background())
	p.pushURL = srv.URL + "/api/push/" + token
	p.push(context.Background())
	if got := logs.String(); strings.Contains(got, token) || !strings.Contains(got, "invalid push_url") || !strings.Contains(got, "push failed") {
		t.Fatal("expected URL/redirect diagnostics without the synthetic Kuma token")
	}
}

func TestPusherDoesNotFollowRedirect(t *testing.T) {
	const token = "fixture-kuma-redirect-token"
	var pushes, redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushes.Add(1)
		http.Redirect(w, r, target.URL+"/other", http.StatusFound)
	}))
	defer origin.Close()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	p := New(origin.URL+"/api/push/"+token, time.Minute, time.Second, func() (string, string) { return "up", "streaming" }, logger)
	p.push(context.Background())
	if pushes.Load() != 1 || redirected.Load() != 0 {
		t.Errorf("origin requests = %d, redirect target requests = %d; want 1 and 0", pushes.Load(), redirected.Load())
	}
	if got := logs.String(); !strings.Contains(got, "status=302") || strings.Contains(got, token) || strings.Contains(got, target.URL) {
		t.Error("expected a safe HTTP status warning without the push token or redirect destination")
	}
}

func TestPusherRejectedResponseWarns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":false,"msg":"Monitor not found"}`)
	}))
	defer srv.Close()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	p := New(srv.URL+"/push/tok", time.Hour, time.Second, func() (string, string) { return "up", "streaming" }, logger)
	p.push(context.Background())
	if !strings.Contains(logBuf.String(), "rejected") {
		t.Errorf("expected rejection warning, got: %s", logBuf.String())
	}
}
