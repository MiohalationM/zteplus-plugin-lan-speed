package applet

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	summaryTimeout      = 4 * time.Second
	summaryHeartbeat    = 60 * time.Second
	summaryMinChangeGap = 2 * time.Second
	summaryMaxTextRunes = 256
	summaryMaxMetrics   = 6
)

type summaryPayload struct {
	Text    string            `json:"text"`
	Metrics map[string]string `json:"metrics,omitempty"`
}

type summaryReporter struct {
	endpoint string
	token    string
	client   *http.Client
	build    func() summaryPayload
	wake     chan struct{}
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func newSummaryReporterFromEnv(build func() summaryPayload) *summaryReporter {
	return newSummaryReporter(os.Getenv("RPKG_HOST_API"), os.Getenv("RPKG_HOST_TOKEN"), build)
}

func newSummaryReporter(hostAPI, token string, build func() summaryPayload) *summaryReporter {
	base := strings.TrimRight(strings.TrimSpace(hostAPI), "/")
	token = strings.TrimSpace(token)
	if base == "" || token == "" || build == nil {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return nil
	}
	return &summaryReporter{
		endpoint: base + "/v1/summary",
		token:    token,
		client: &http.Client{
			Timeout:       summaryTimeout,
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		build: build,
		wake:  make(chan struct{}, 1),
	}
}

func (r *summaryReporter) start(parent context.Context) {
	if r == nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		var lastSent []byte
		var lastAt time.Time
		flush := func(force bool) {
			data, err := marshalSummary(r.build())
			if err != nil {
				return
			}
			now := time.Now()
			if !force && bytes.Equal(data, lastSent) {
				return
			}
			if !force && !lastAt.IsZero() && now.Sub(lastAt) < summaryMinChangeGap {
				return
			}
			if r.post(ctx, data) {
				lastSent = data
				lastAt = now
			}
		}
		flush(true)
		ticker := time.NewTicker(summaryHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
				flush(false)
			case <-ticker.C:
				flush(true)
			}
		}
	}()
}

func (r *summaryReporter) trigger() {
	if r == nil {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *summaryReporter) stop() {
	if r == nil {
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
}

func (r *summaryReporter) post(ctx context.Context, body []byte) bool {
	if r == nil || len(body) == 0 {
		return false
	}
	reqCtx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func marshalSummary(p summaryPayload) ([]byte, error) {
	p.Text = clipRunes(strings.TrimSpace(p.Text), summaryMaxTextRunes)
	if len(p.Metrics) > 0 {
		clean := make(map[string]string, min(len(p.Metrics), summaryMaxMetrics))
		for k, v := range p.Metrics {
			if len(clean) >= summaryMaxMetrics {
				break
			}
			k = clipRunes(strings.TrimSpace(k), 32)
			v = clipRunes(strings.TrimSpace(v), 64)
			if k != "" && v != "" {
				clean[k] = v
			}
		}
		p.Metrics = clean
	}
	return json.Marshal(p)
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
