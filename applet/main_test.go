package applet

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestApp(t *testing.T, opts monitorOptions) (*speedServer, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	logger := log.New(io.Discard, "", 0)
	s, err := newSpeedServer(dir, logger, opts)
	if err != nil {
		t.Fatalf("newSpeedServer: %v", err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(func() {
		ts.Close()
		s.monitor.stop()
	})
	return s, ts
}

func TestPingEndpoint(t *testing.T) {
	_, ts := newTestApp(t, monitorOptions{})
	resp, err := http.Get(ts.URL + "/api/ping")
	if err != nil {
		t.Fatalf("GET /api/ping: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

func TestDownloadClampAndContent(t *testing.T) {
	s, ts := newTestApp(t, monitorOptions{})

	// Below minimum clamps to 64 KiB.
	resp, err := http.Get(ts.URL + "/api/download?bytes=100")
	if err != nil {
		t.Fatalf("GET min download: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(body) != minDLBytes {
		t.Fatalf("min clamp: status=%d len=%d want=%d", resp.StatusCode, len(body), minDLBytes)
	}
	if !bytes.Equal(body, s.noise[:minDLBytes]) {
		t.Fatalf("download payload mismatch with reusable noise slice")
	}
	if resp.Header.Get("Content-Type") != "application/octet-stream" ||
		resp.Header.Get("Cache-Control") != "no-store" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected download headers: %v", resp.Header)
	}

	// Above maximum clamps to 16 MiB (verify via Content-Length without wasting time reading 16 MiB twice).
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/download?bytes=999999999", nil)
	respMax, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET max download: %v", err)
	}
	if respMax.ContentLength != maxDLBytes {
		respMax.Body.Close()
		t.Fatalf("max clamp Content-Length = %d, want %d", respMax.ContentLength, maxDLBytes)
	}
	n, _ := io.Copy(io.Discard, respMax.Body)
	respMax.Body.Close()
	if n != maxDLBytes {
		t.Fatalf("max clamp streamed %d bytes, want %d", n, maxDLBytes)
	}

	// Invalid query returns 400.
	respBad, err := http.Get(ts.URL + "/api/download?bytes=abc")
	if err != nil {
		t.Fatalf("GET bad bytes: %v", err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad bytes status = %d, want 400", respBad.StatusCode)
	}

	// Concurrency semaphore rejects 5th stream.
	for range maxConcurrentIO {
		if !s.acquireStream() {
			t.Fatalf("expected to acquire stream slot")
		}
	}
	respBusy, err := http.Get(ts.URL + "/api/download?bytes=65536")
	if err != nil {
		t.Fatalf("GET busy download: %v", err)
	}
	respBusy.Body.Close()
	for range maxConcurrentIO {
		s.releaseStream()
	}
	if respBusy.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("busy status = %d, want 429", respBusy.StatusCode)
	}
}

func TestUploadCalculationAndLimit(t *testing.T) {
	_, ts := newTestApp(t, monitorOptions{})

	payload := bytes.Repeat([]byte{0x5a}, 512*1024)
	resp, err := http.Post(ts.URL+"/api/upload", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /api/upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		Bytes      int64   `json:"bytes"`
		DurationMS float64 `json:"duration_ms"`
		Mbps       float64 `json:"mbps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode upload JSON: %v", err)
	}
	if out.Bytes != int64(len(payload)) || out.DurationMS < 0 || out.Mbps <= 0 {
		t.Fatalf("unexpected upload stats: %+v", out)
	}

	// Exceeding 16 MiB returns 413.
	over := io.LimitReader(zeroReader{}, maxULBytes+1)
	respOver, err := http.Post(ts.URL+"/api/upload", "application/octet-stream", over)
	if err != nil {
		t.Fatalf("POST oversized upload: %v", err)
	}
	respOver.Body.Close()
	if respOver.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want 413", respOver.StatusCode)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestResultsRingValidationAndClear(t *testing.T) {
	s, ts := newTestApp(t, monitorOptions{})

	// Invalid payloads rejected.
	for _, bad := range []string{
		`{"ping_ms":-1,"down_mbps":100}`,
		`{"ping_ms":0,"jitter_ms":0,"down_mbps":0,"up_mbps":0}`,
		`{"down_mbps":999999}`,
		`not-json`,
	} {
		resp, err := http.Post(ts.URL+"/api/results", "application/json", strings.NewReader(bad))
		if err != nil {
			t.Fatalf("POST bad result: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad payload %s -> status %d, want 400", bad, resp.StatusCode)
		}
	}

	// Location trimmed to 32 runes and ring capped at 20.
	longLoc := strings.Repeat("厅", 40)
	for i := 1; i <= 25; i++ {
		body := map[string]any{
			"location":  longLoc,
			"ping_ms":   float64(i),
			"jitter_ms": 1.25,
			"down_mbps": float64(100 + i),
			"up_mbps":   float64(50 + i),
		}
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/results", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "192.0.2.10, 127.0.0.1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST result %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST result %d status = %d, want 201", i, resp.StatusCode)
		}
	}

	items := s.listResults()
	if len(items) != maxResultEntries {
		t.Fatalf("results len = %d, want %d", len(items), maxResultEntries)
	}
	if items[0].DownMbps != 125 || items[len(items)-1].DownMbps != 106 {
		t.Fatalf("unexpected ring order: first=%v last=%v", items[0].DownMbps, items[len(items)-1].DownMbps)
	}
	if gotRunes := len([]rune(items[0].Location)); gotRunes != maxLocationRunes {
		t.Fatalf("location runes = %d, want %d", gotRunes, maxLocationRunes)
	}
	if items[0].ClientIP != "192.0.2.10" {
		t.Fatalf("client_ip = %q, want 192.0.2.10", items[0].ClientIP)
	}

	// Ensure zero flash writes for speed results.
	entries, err := os.ReadDir(s.monitor.dataDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero flash files from speed results, got %v", entries)
	}

	// DELETE clears ring.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/results", nil)
	respDel, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /api/results: %v", err)
	}
	respDel.Body.Close()
	if respDel.StatusCode != http.StatusOK || len(s.listResults()) != 0 {
		t.Fatalf("expected cleared ring after DELETE, got status=%d len=%d", respDel.StatusCode, len(s.listResults()))
	}
}

func TestMonitorTCPProbeAndStats(t *testing.T) {
	// Real local TCP listener (100% offline loopback).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// Reserve and close a port so dial fails immediately.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dead port: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	s, ts := newTestApp(t, monitorOptions{
		timeout:     500 * time.Millisecond,
		freeSpaceFn: func(string) (uint64, error) { return 10 * 1024 * 1024, nil },
	})

	// Configure targets: 1 alive, 1 closed.
	targetsPayload, _ := json.Marshal(map[string]any{
		"targets": []MonitorTarget{
			{ID: "loop-ok", Name: "回环正常", Address: ln.Addr().String()},
			{ID: "loop-down", Name: "回环关闭", Address: deadAddr},
		},
	})
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/monitor/targets", bytes.NewReader(targetsPayload))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT targets: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT targets status = %d, want 200", putResp.StatusCode)
	}

	// Verify targets.json persisted with 0600 permissions.
	fi, err := os.Stat(filepath.Join(s.monitor.dataDir, targetsFileName))
	if err != nil {
		t.Fatalf("stat targets.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("targets.json perm = %o, want 0600", fi.Mode().Perm())
	}

	// Probe twice via HTTP API.
	for range 2 {
		resp, err := http.Post(ts.URL+"/api/monitor/probe", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("POST probe: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST probe status = %d, want 200", resp.StatusCode)
		}
	}

	respGet, err := http.Get(ts.URL + "/api/monitor")
	if err != nil {
		t.Fatalf("GET /api/monitor: %v", err)
	}
	defer respGet.Body.Close()
	var snap MonitorSnapshot
	if err := json.NewDecoder(respGet.Body).Decode(&snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.IntervalS != 60 || len(snap.Targets) != 2 {
		t.Fatalf("unexpected snapshot header: interval=%d targets=%d", snap.IntervalS, len(snap.Targets))
	}
	okT, downT := snap.Targets[0], snap.Targets[1]
	if !okT.LatestOK || okT.OKCount != 2 || okT.LossPct != 0 || okT.MaxMS < okT.MinMS {
		t.Fatalf("unexpected ok target stats: %+v", okT)
	}
	if downT.LatestOK || downT.OKCount != 0 || downT.LossPct != 100 {
		t.Fatalf("unexpected down target stats: %+v", downT)
	}

	// Check /api/status summarizes monitor and speed state cleanly.
	respSt, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer respSt.Body.Close()
	if respSt.StatusCode != http.StatusOK {
		t.Fatalf("/api/status = %d, want 200", respSt.StatusCode)
	}
	var statusObj map[string]any
	if err := json.NewDecoder(respSt.Body).Decode(&statusObj); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	monMap, _ := statusObj["monitor"].(map[string]any)
	if monMap["online_count"] != float64(1) || monMap["target_count"] != float64(2) {
		t.Fatalf("unexpected status monitor summary: %+v", monMap)
	}
}

func TestMonitorProbeRateLimitAndFlashFloor(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var dialCalls atomic.Int32
	s, ts := newTestApp(t, monitorOptions{
		dialFn: func(ctx context.Context, _ string) error {
			if dialCalls.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		freeSpaceFn: func(string) (uint64, error) {
			return flashFloorBytes, nil // missing 64 KiB margin -> must reject
		},
	})

	// Reject save when below flash floor + margin.
	badSave := `{"targets":[{"id":"a","name":"测试","address":"127.0.0.1:80"}]}`
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/monitor/targets", strings.NewReader(badSave))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT targets low space: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("low space status = %d, want 507", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(s.monitor.dataDir, targetsFileName)); !os.IsNotExist(err) {
		t.Fatalf("targets.json must not be created when flash floor check fails")
	}

	// Reject invalid target specs.
	for _, invalid := range []string{
		`{"targets":[]}`,
		`{"targets":[{"address":"not-host-port"}]}`,
		`{"targets":[{"address":"127.0.0.1:70000"}]}`,
		`{"targets":[{"address":"127.0.0.1:80"},{"address":"127.0.0.1:80"}]}`,
	} {
		r, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/monitor/targets", strings.NewReader(invalid))
		rp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("PUT invalid: %v", err)
		}
		rp.Body.Close()
		if rp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid targets %s -> %d, want 400", invalid, rp.StatusCode)
		}
	}

	// Concurrent probeNow is rate-limited to 1 active run.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp1, err := http.Post(ts.URL+"/api/monitor/probe", "application/json", strings.NewReader("{}"))
		if err == nil {
			resp1.Body.Close()
		}
	}()
	<-started
	resp2, err := http.Post(ts.URL+"/api/monitor/probe", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("second concurrent probe: %v", err)
	}
	resp2.Body.Close()
	close(release)
	wg.Wait()
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("concurrent probe status = %d, want 429", resp2.StatusCode)
	}
}

func TestComputeTargetStatusP95AndRingCap(t *testing.T) {
	cfg := MonitorTarget{ID: "t1", Name: "样本测试", Address: "127.0.0.1:443"}
	samples := make([]ProbeSample, 0, 100)
	for i := 1; i <= 95; i++ {
		samples = append(samples, ProbeSample{T: int64(i * 1000), MS: float64(i), OK: true})
	}
	for i := 96; i <= 100; i++ {
		samples = append(samples, ProbeSample{T: int64(i * 1000), MS: 0, OK: false})
	}
	st := computeTargetStatus(cfg, samples)
	if st.TotalCount != 100 || st.OKCount != 95 || st.LossPct != 5.0 || st.LatestOK {
		t.Fatalf("unexpected counts/loss: %+v", st)
	}
	if st.MinMS != 1 || st.MaxMS != 95 || st.P95MS != 91 || st.AvgMS != 48 {
		t.Fatalf("unexpected latency stats: %+v", st)
	}
}

func TestEmbeddedWebAssetsCSPAndSDKRules(t *testing.T) {
	_, ts := newTestApp(t, monitorOptions{})

	extURL := regexp.MustCompile(`https?://|//cdn\.|fonts\.googleapis`)
	scriptTag := regexp.MustCompile(`(?is)<script\b[^>]*>`)
	inlineHandler := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	leadingAPI := regexp.MustCompile(`sdk\.api\(\s*['"]/api/`)

	for _, path := range []string{"/", "/style.css", "/app.js"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s missing nosniff header", path)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing no-store header", path)
		}
		text := string(raw)
		checkText := text
		if path == "/app.js" {
			checkText = strings.ReplaceAll(checkText, "http://www.w3.org/2000/svg", "")
		}
		if extURL.MatchString(checkText) {
			t.Fatalf("%s contains forbidden external URL", path)
		}
		if path == "/" {
			for _, tag := range scriptTag.FindAllString(text, -1) {
				if !strings.Contains(strings.ToLower(tag), "src=") {
					t.Fatalf("index.html contains forbidden inline <script>: %s", tag)
				}
			}
			if inlineHandler.MatchString(text) {
				t.Fatalf("index.html contains forbidden inline on*= handler")
			}
			if !strings.Contains(text, "/api/v1/rpkg-sdk/theme.css") ||
				!strings.Contains(text, "/api/v1/rpkg-sdk/bridge.js") {
				t.Fatalf("index.html must load ZTEPlus rpkg-sdk assets")
			}
		}
		if path == "/app.js" {
			if leadingAPI.MatchString(text) {
				t.Fatalf("app.js calls sdk.api('/api/...') with leading slash instead of plugin-relative 'api/...'")
			}
		}
	}
}
