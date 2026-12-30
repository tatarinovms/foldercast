package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"folder-radio/internal/api"
	"folder-radio/internal/config"
	"folder-radio/internal/fanout"
)

func loopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func openAudio(t *testing.T, url string) *http.Response {
	t.Helper()
	client := &http.Client{Timeout: 25 * time.Second}
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		r, err := client.Get(url)
		if err == nil {
			if r.StatusCode == http.StatusOK && r.Header.Get("Content-Type") == "audio/mpeg" {
				t.Cleanup(func() { _ = r.Body.Close() })
				return r
			}
			_ = r.Body.Close()
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatal("HTTP audio did not become ready")
	return nil
}

func readAudio(t *testing.T, r *http.Response, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(r.Body, b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLoopbackHTTPAudioIndependentEncodersAndRTMPLoss(t *testing.T) {
	ffmpeg, ffprobe := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg.HTTPAudio.Enabled, cfg.HTTPAudio.Listen = true, occupied.Addr().String()
	cfg.HTTP.Listen = loopbackAddr(t)
	cfg.Stream.AudioSampleRate = 48000
	cfg.Stream.ReconnectDelay = config.Duration(500 * time.Millisecond)
	cfg.Audio.Processing = config.Processing{LimiterDBFS: -2}
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=800:duration=45", filepath.Join(cfg.Audio.Folder, "signal.wav"))
	const syntheticKey = "fixture-rtmp-reconnect-key"
	cfg.RTMP.URL = "rtmp://" + loopbackAddr(t) + "/live"
	cfg.RTMP.Key = syntheticKey
	urlRTMP := cfg.OutputURL()
	startReceiver := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-listen", "1", "-timeout", "10", "-i", urlRTMP, "-map", "0", "-c", "copy", "-f", "null", "-")
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		stop := func() { cancel(); <-done }
		t.Cleanup(stop)
		return stop
	}
	stopReceiver := startReceiver()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{ReplaceAttr: redactAttr(cfg.Redactor())}))
	a, err := newApp(context.Background(), &cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	stopApp := runAppTest(t, a)
	probe := func(wantHealth int) {
		t.Helper()
		client := &http.Client{Timeout: 2 * time.Second}
		request := func(method, path string, want int) []byte {
			t.Helper()
			req, err := http.NewRequest(method, "http://"+cfg.HTTP.Listen+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req) // legacy endpoints require no Authorization or Origin
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != want || resp.Header.Get("WWW-Authenticate") != "" {
				t.Fatalf("%s %s: got %d, want %d without a Basic challenge; read error: %v", method, path, resp.StatusCode, want, err)
			}
			if strings.Contains(string(body), syntheticKey) || strings.Contains(fmt.Sprint(resp.Header), syntheticKey) {
				t.Fatalf("%s %s leaked the stream key", method, path)
			}
			return body
		}
		wantBody := "ok\n"
		if wantHealth != http.StatusOK {
			wantBody = "unhealthy: ffmpeg is not running\n"
		}
		if got := request(http.MethodGet, "/healthz", wantHealth); string(got) != wantBody {
			t.Errorf("healthz body = %q, want %q", got, wantBody)
		}
		if got := request(http.MethodHead, "/healthz", wantHealth); len(got) != 0 {
			t.Error("HEAD /healthz returned a body")
		}
		var status api.Status
		if err := json.Unmarshal(request(http.MethodGet, "/status", http.StatusOK), &status); err != nil {
			t.Fatal(err)
		}
		if wantHealth == http.StatusOK && (status.StreamState != "streaming" || !status.FFmpegActive || status.LastProgressAt == "") {
			t.Errorf("healthy legacy status not streaming: %+v", status)
		} else if wantHealth != http.StatusOK && (status.StreamState == "streaming" || status.LastProgressAt != "") {
			t.Errorf("unhealthy legacy status reported stale output: %+v", status)
		}
	}
	waitFor(t, a, "initial RTMP", a.Healthy)
	probe(http.StatusOK) // RTMP is healthy even though the audio port is occupied.
	rtmp := a.testSession()
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	url := "http://" + cfg.HTTPAudio.Listen + cfg.HTTPAudio.Path
	first := openAudio(t, url)
	mp3 := a.audio.session.Load()
	out := filepath.Join(dir, "stream.mp3")
	fixtureFile(t, out, readAudio(t, first, 20000))
	rate := strings.TrimSpace(string(runMedia(t, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,sample_rate", "-of", "csv=p=0", out)))
	if rate != "mp3,48000" {
		t.Fatalf("HTTP encoder format: %q", rate)
	}
	pcm := capturePCM(t, ffmpeg, out)
	if len(pcm) < 6*pcmWindow || classifyTone(pcm[4*pcmWindow:6*pcmWindow]) != 800 {
		t.Fatal("HTTP output did not decode to the 800 Hz synthetic tone")
	}

	pos := a.pl.State().PositionSeconds
	before := rtmp.Progress().OutTime()
	killEncoder(t, mp3.PID())
	waitFor(t, a, "unchanged RTMP encoder advanced through MP3 failure", func() bool {
		return a.testSession() == rtmp && rtmp.Progress().OutTime() > before+500000
	})
	if n, err := io.Copy(io.Discard, io.LimitReader(first.Body, 128000)); err != nil || n >= 128000 {
		t.Fatalf("MP3 failure did not end previous response cleanly: %d / %v", n, err)
	}
	second := openAudio(t, url)
	mp3Recovered := a.audio.session.Load()
	if mp3Recovered == nil || mp3Recovered == mp3 || a.Status().FFmpegRestarts != 0 {
		t.Fatal("MP3 failure did not independently replace just the MP3 encoder")
	}
	if a.pl.State().PositionSeconds <= pos {
		t.Fatal("playback rewound after MP3 failure")
	}

	before = mp3Recovered.Progress().OutTime()
	pos = a.pl.State().PositionSeconds
	killEncoder(t, rtmp.PID())
	stopReceiver()
	stopReceiver = startReceiver()
	readAudio(t, second, 20000)
	waitFor(t, a, "same HTTP response advancing through RTMP kill and RTMP recovered", func() bool {
		return a.Healthy() && a.testSession() != rtmp && a.audio.session.Load() == mp3Recovered && mp3Recovered.Progress().OutTime() > before+500000
	})
	if a.pl.State().PositionSeconds <= pos {
		t.Fatal("playback rewound after RTMP failure")
	}

	rtmp = a.testSession()
	restartsBefore := a.Status().FFmpegRestarts
	before = mp3Recovered.Progress().OutTime()
	stopReceiver() // network loss, not an encoder signal
	readAudio(t, second, 20000)
	waitFor(t, a, "RTMP connection lost, original HTTP response still advancing", func() bool {
		return !a.Healthy() && a.testSession() != rtmp && a.audio.session.Load() == mp3Recovered && mp3Recovered.Progress().OutTime() > before+500000
	})
	probe(http.StatusServiceUnavailable)
	pos = a.pl.State().PositionSeconds
	startReceiver() // same address, without signaling the publisher
	waitFor(t, a, "fresh RTMP output after the sink returns", func() bool {
		st := a.Status()
		return st.StreamState == "streaming" && st.FFmpegRestarts > restartsBefore &&
			st.LastError == "" && st.LastProgressAt != "" && a.testSession() != rtmp
	})
	probe(http.StatusOK)
	readAudio(t, second, 20000)
	if a.audio.session.Load() != mp3Recovered || a.pl.State().PositionSeconds <= pos {
		t.Fatal("RTMP recovery restarted HTTP audio or rewound playback")
	}
	for _, path := range []string{"/status", "/healthz", "/admin/"} {
		r, err := http.Get("http://" + cfg.HTTPAudio.Listen + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != 404 {
			t.Fatalf("audio listener served management route %s: %d", path, r.StatusCode)
		}
	}
	stopApp() // join the logger's writers before reading the captured output
	if output := logs.String(); strings.Contains(output, urlRTMP) || strings.Contains(output, syntheticKey) {
		t.Fatal("RTMP outage/recovery logs exposed the configured destination or stream key")
	}
	t.Log("decoded 48 kHz MP3 and 800 Hz tone; RTMP recovered after receiver loss without interrupting the HTTP response")
}

func killEncoder(t *testing.T, pid int) {
	t.Helper()
	p, err := os.FindProcess(pid)
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestHTTPAudioRejectsEffectiveManagementBind(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg, _ := mediaConfig(t)
	cfg.RTMP.Disabled = true
	cfg.HTTPAudio.Enabled, cfg.HTTPAudio.Listen = true, ln.Addr().String()
	a := captureApp(t, &cfg, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.runListener(ctx, ln); err == nil || !strings.Contains(err.Error(), "http_audio.listen must be separate") {
		t.Fatalf("overlapping effective listeners were not rejected: %v", err)
	}
}

func TestHTTPAudioOnlyListenerReadiness(t *testing.T) {
	localMediaTools(t)
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg, _ := mediaConfig(t)
	cfg.RTMP.Disabled = true
	cfg.HTTPAudio.Enabled, cfg.HTTPAudio.Listen = true, occupied.Addr().String()
	a := captureApp(t, &cfg, "")
	start := func(ctx context.Context, f func(context.Context)) func() {
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); f(ctx) }()
		stop := func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("audio worker did not exit")
			}
		}
		t.Cleanup(stop)
		return stop
	}
	ctx := context.Background()
	start(ctx, a.playSharedPCM)
	start(ctx, a.superviseAudio)
	stopListener := start(ctx, a.serveAudio)
	management := httptest.NewServer(a.httpHandler("127.0.0.1:0"))
	defer management.Close()
	sample := func(path string) (*http.Response, []byte) {
		t.Helper()
		r, err := management.Client().Get(management.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		return r, body
	}
	check := func(code int, state, lastError string) {
		t.Helper()
		r, _ := sample("/healthz")
		if r.StatusCode != code {
			t.Errorf("healthz = %d, want %d", r.StatusCode, code)
		}
		r, body := sample("/status")
		var status api.Status
		if r.StatusCode != http.StatusOK || json.Unmarshal(body, &status) != nil || status.StreamState != state || status.LastError != lastError || !status.FFmpegActive || status.LastProgressAt == "" {
			t.Errorf("status = %d %s; want state=%s error=%q with live encoder progress", r.StatusCode, body, state, lastError)
		}
	}
	waitFor(t, a, "MP3 encoder progress while port is occupied", func() bool {
		s := a.audio.session.Load()
		if s == nil {
			return false
		}
		_, healthy := s.OutputHealth()
		return healthy
	})
	session := a.audio.session.Load()
	check(http.StatusServiceUnavailable, "error", "http_audio_listener_unavailable")
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	r := openAudio(t, "http://"+cfg.HTTPAudio.Listen+cfg.HTTPAudio.Path)
	readAudio(t, r, 1024)
	check(http.StatusOK, "fallback", "")
	stopListener()
	check(http.StatusServiceUnavailable, "error", "http_audio_listener_unavailable")
	if a.audio.session.Load() != session {
		t.Error("listener lifecycle restarted the MP3 encoder")
	}
}

func TestHTTPAudioOnlyFallbackAndRecovery(t *testing.T) {
	ffmpeg, _ := localMediaTools(t)
	cfg, dir := mediaConfig(t)
	cfg.RTMP.Disabled = true
	cfg.HTTPAudio.Enabled, cfg.HTTPAudio.Listen = true, loopbackAddr(t)
	cfg.Video.Image = "" // no video or RTMP prerequisites
	cfg.Video.FontPath = "/nonexistent-font"
	a := captureApp(t, &cfg, "")
	runAppTest(t, a)
	r := openAudio(t, "http://"+cfg.HTTPAudio.Listen+cfg.HTTPAudio.Path)
	out := filepath.Join(dir, "fallback.mp3")
	fixtureFile(t, out, readAudio(t, r, 16000))
	pcm := capturePCM(t, ffmpeg, out)
	if len(pcm) < 6*pcmWindow || classifyTone(pcm[4*pcmWindow:6*pcmWindow]) != 0 || a.Status().StreamState != "fallback" || a.art != nil {
		t.Fatal("audio-only output did not start in fallback with decoded silence and no artwork")
	}
	s := a.audio.session.Load()
	runMedia(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=400:duration=8", filepath.Join(cfg.Audio.Folder, "signal.wav"))
	a.rescanOnce(context.Background())
	waitFor(t, a, "audio-only playlist recovery", func() bool { return a.Status().StreamState == "streaming" })
	fixtureFile(t, out, readAudio(t, r, 32000))
	pcm = capturePCM(t, ffmpeg, out)
	if len(pcm) < 6*pcmWindow || classifyTone(pcm[len(pcm)-4*pcmWindow:len(pcm)-2*pcmWindow]) != 400 || a.audio.session.Load() != s {
		t.Fatal("audio-only output did not recover on the same connection and encoder")
	}
}

type smallSendBuffer struct{ net.Listener }

func (l smallSendBuffer) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		_ = c.(*net.TCPConn).SetWriteBuffer(4096)
	}
	return c, err
}

type byteCounter struct{ atomic.Int64 }

func (b *byteCounter) Write(p []byte) (int, error) {
	b.Add(int64(len(p)))
	return len(p), nil
}

func TestSlowHTTPAudioSocketDoesNotBlockFanout(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := fanout.New(2, 32)
	chunk := make([]byte, 4096)
	_, _ = h.Write(chunk) // mark the generation ready
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = serveAudioListener(ctx, smallSendBuffer{ln}, audioHandler("/test.mp3", h))
	}()
	t.Cleanup(func() { cancel(); <-done })
	conn, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.(*net.TCPConn).SetReadBuffer(1024)
	_, _ = fmt.Fprintf(conn, "GET /test.mp3 HTTP/1.1\r\nHost: %s\r\n\r\n", ln.Addr())
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	// Receive at least part of the header to synchronize subscription, then
	// stop reading completely so the TCP window eventually closes.
	if _, err := io.ReadFull(conn, make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	fast := openAudio(t, "http://"+ln.Addr().String()+"/test.mp3")
	var read byteCounter
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); _, _ = io.Copy(&read, fast.Body) }()
	defer func() { _ = fast.Body.Close(); <-readerDone }()
	tick := time.NewTicker(4 * time.Millisecond)
	defer tick.Stop()
	until := time.NewTimer(7 * time.Second)
	defer until.Stop()
	for {
		select {
		case <-until.C:
			t.Fatal("slow socket did not release its bounded slot")
		case <-tick.C:
			_, _ = h.Write(chunk)
			select {
			case <-readerDone:
				t.Fatal("fast client disconnected")
			default:
			}
			if replacement := h.Subscribe(true); replacement != nil {
				replacement.Close()
				if read.Load() < 128<<10 {
					t.Fatal("fast client did not keep receiving")
				}
				before := read.Load()
				for range 10 {
					<-tick.C
					_, _ = h.Write(chunk)
				}
				if read.Load() <= before {
					t.Fatal("fast socket did not advance after slow socket eviction")
				}
				t.Logf("slow TCP client released its slot; fast connection read %d bytes", read.Load())
				return
			}
		}
	}
}
