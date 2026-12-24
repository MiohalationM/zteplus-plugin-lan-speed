package applet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSummaryReporterSkipsWhenUnsetOrNonLoopback(t *testing.T) {
	t.Setenv("RPKG_HOST_API", "")
	t.Setenv("RPKG_HOST_TOKEN", "")
	if r := newSummaryReporterFromEnv(func() summaryPayload { return summaryPayload{Text: "ok"} }); r != nil {
		t.Fatal("expected nil reporter when env unset")
	}
	if r := newSummaryReporter("http://example.com:9099", "tok", func() summaryPayload { return summaryPayload{Text: "ok"} }); r != nil {
		t.Fatal("expected nil reporter for non-loopback host")
	}
	var nilRep *summaryReporter
	nilRep.start(context.Background())
	nilRep.trigger()
	nilRep.stop()
}

func TestSummaryReporterPostsAuthAndMetrics(t *testing.T) {
	var hits atomic.Int32
	var gotAuth, gotPath string
	var got summaryPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, _ := newTestApp(t, monitorOptions{})
	s.resMu.Lock()
	s.results = []SpeedResult{{
		ID: 1, Location: "客厅 5G", ClientIP: "192.0.2.10", PingMS: 4.2, DownMbps: 612.5, UpMbps: 420.1,
	}}
	s.resMu.Unlock()

	r := newSummaryReporter(srv.URL, "secret-tok", s.buildSummary)
	if r == nil {
		t.Fatal("expected reporter")
	}
	data, err := marshalSummary(s.buildSummary())
	if err != nil {
		t.Fatalf("marshalSummary: %v", err)
	}
	if !r.post(context.Background(), data) {
		t.Fatal("expected post to succeed")
	}
	if hits.Load() != 1 || gotPath != "/v1/summary" || gotAuth != "Bearer secret-tok" {
		t.Fatalf("unexpected request: hits=%d path=%q auth=%q", hits.Load(), gotPath, gotAuth)
	}
	if !strings.Contains(got.Text, "612.5") || got.Metrics["clients"] != "1" || got.Metrics["down_mbps"] != "612.5" {
		t.Fatalf("unexpected summary payload: %+v", got)
	}
}
