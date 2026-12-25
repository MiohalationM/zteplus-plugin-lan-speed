package applet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultProbeInterval = 60 * time.Second
	defaultProbeTimeout  = 2 * time.Second
	maxProbeSamples      = 120 // 2 hours at 60s interval
	minMonitorTargets    = 1
	maxMonitorTargets    = 6
	maxTargetsBody       = 16 * 1024
	flashFloorBytes      = uint64(2621440) // 2.5 MiB safety floor
	flashMarginBytes     = uint64(65536)   // 64 KiB write margin
	targetsFileName      = "targets.json"
)

var targetIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

// MonitorTarget configures a TCP endpoint probed by the link quality monitor.
type MonitorTarget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"`
}

// ProbeSample represents a single TCP handshake measurement kept in RAM.
type ProbeSample struct {
	T  int64   `json:"t"`
	MS float64 `json:"ms"`
	OK bool    `json:"ok"`
}

// TargetStatus combines a target definition, summary statistics, and series.
type TargetStatus struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	Address    string        `json:"address"`
	LatestOK   bool          `json:"latest_ok"`
	LatestMS   float64       `json:"latest_ms"`
	AvgMS      float64       `json:"avg_ms"`
	MinMS      float64       `json:"min_ms"`
	MaxMS      float64       `json:"max_ms"`
	P95MS      float64       `json:"p95_ms"`
	LossPct    float64       `json:"loss_pct"`
	OKCount    int           `json:"ok_count"`
	TotalCount int           `json:"total_count"`
	Series     []ProbeSample `json:"series"`
}

// MonitorSnapshot is returned by GET /api/monitor and POST /api/monitor/probe.
type MonitorSnapshot struct {
	IntervalS  int            `json:"interval_s"`
	MaxSamples int            `json:"max_samples"`
	UpdatedAt  string         `json:"updated_at"`
	Targets    []TargetStatus `json:"targets"`
}

type monitorOptions struct {
	interval    time.Duration
	timeout     time.Duration
	dialFn      func(ctx context.Context, addr string) error
	freeSpaceFn func(dir string) (uint64, error)
	nowFn       func() time.Time
}

type targetState struct {
	cfg     MonitorTarget
	samples []ProbeSample
}

// Monitor runs periodic concurrent TCP dial probes and stores a bounded RAM ring.
type Monitor struct {
	dataDir     string
	logger      *log.Logger
	interval    time.Duration
	timeout     time.Duration
	dialFn      func(ctx context.Context, addr string) error
	freeSpaceFn func(dir string) (uint64, error)
	nowFn       func() time.Time

	mu        sync.RWMutex
	targets   []*targetState
	updatedAt time.Time

	probeMu sync.Mutex
	onProbe func()
	wg      sync.WaitGroup
	bgCtx   context.Context
	cancel  context.CancelFunc
}

func defaultMonitorTargets() []MonitorTarget {
	return []MonitorTarget{
		{ID: "alidns", Name: "阿里 DNS (TCP 443)", Address: "223.5.5.5:443"},
		{ID: "dnspod", Name: "腾讯 DNSPod (TCP 443)", Address: "1.12.12.12:443"},
		{ID: "router", Name: "本机控制面", Address: "127.0.0.1:9099"},
	}
}

func newMonitor(dataDir string, logger *log.Logger, opts monitorOptions) (*Monitor, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	if opts.interval <= 0 {
		opts.interval = defaultProbeInterval
	}
	if opts.timeout <= 0 {
		opts.timeout = defaultProbeTimeout
	}
	if opts.nowFn == nil {
		opts.nowFn = time.Now
	}
	if opts.freeSpaceFn == nil {
		opts.freeSpaceFn = fsFreeBytes
	}
	if opts.dialFn == nil {
		timeout := opts.timeout
		opts.dialFn = func(ctx context.Context, addr string) error {
			conn, err := dialTCPWithLoopbackDNSFallback(ctx, "tcp", addr, timeout, nil, loopbackDNSAddr())
			if err != nil {
				return err
			}
			_ = conn.Close()
			return nil
		}
	}
	m := &Monitor{
		dataDir:     dataDir,
		logger:      logger,
		interval:    opts.interval,
		timeout:     opts.timeout,
		dialFn:      opts.dialFn,
		freeSpaceFn: opts.freeSpaceFn,
		nowFn:       opts.nowFn,
	}
	loaded := m.loadTargets()
	m.targets = make([]*targetState, len(loaded))
	for i, t := range loaded {
		m.targets[i] = &targetState{
			cfg:     t,
			samples: make([]ProbeSample, 0, maxProbeSamples),
		}
	}
	return m, nil
}

func (m *Monitor) loadTargets() []MonitorTarget {
	path := filepath.Join(m.dataDir, targetsFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.logger.Printf("读取监控目标失败，回退默认目标: %v", err)
		}
		return defaultMonitorTargets()
	}
	var list []MonitorTarget
	if err := json.Unmarshal(raw, &list); err != nil {
		m.logger.Printf("解析 targets.json 失败，回退默认目标: %v", err)
		return defaultMonitorTargets()
	}
	norm, err := validateTargets(list)
	if err != nil {
		m.logger.Printf("targets.json 内容无效，回退默认目标: %v", err)
		return defaultMonitorTargets()
	}
	return norm
}

func validateTargets(in []MonitorTarget) ([]MonitorTarget, error) {
	if len(in) < minMonitorTargets || len(in) > maxMonitorTargets {
		return nil, fmt.Errorf("监控目标数量需在 %d-%d 之间", minMonitorTargets, maxMonitorTargets)
	}
	out := make([]MonitorTarget, 0, len(in))
	seenAddr := make(map[string]bool, len(in))
	seenID := make(map[string]bool, len(in))

	for i, raw := range in {
		addrRaw := strings.TrimSpace(raw.Address)
		host, portStr, err := net.SplitHostPort(addrRaw)
		if err != nil {
			return nil, fmt.Errorf("第 %d 项地址格式无效（需为 host:port）", i+1)
		}
		host = strings.TrimSpace(host)
		if host == "" || strings.ContainsAny(host, " \t\r\n/") {
			return nil, fmt.Errorf("第 %d 项主机名无效", i+1)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("第 %d 项端口需在 1-65535 之间", i+1)
		}
		canonAddr := net.JoinHostPort(host, strconv.Itoa(port))
		if seenAddr[canonAddr] {
			return nil, fmt.Errorf("存在重复的监控地址: %s", canonAddr)
		}
		seenAddr[canonAddr] = true

		name := sanitizeLabel(raw.Name, 32)
		if name == "" {
			name = canonAddr
		}
		id := strings.TrimSpace(raw.ID)
		if id == "" || !targetIDRE.MatchString(id) || seenID[id] {
			id = nextTargetID(i+1, seenID)
		}
		seenID[id] = true

		out = append(out, MonitorTarget{
			ID:      id,
			Name:    name,
			Address: canonAddr,
		})
	}
	return out, nil
}

func nextTargetID(start int, seen map[string]bool) string {
	for n := start; ; n++ {
		cand := fmt.Sprintf("t%d", n)
		if !seen[cand] {
			return cand
		}
	}
}

func (m *Monitor) targetCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.targets)
}

func (m *Monitor) start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	m.bgCtx = ctx
	m.cancel = cancel
	m.mu.Unlock()

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// Immediate initial probe without blocking HTTP listen startup.
		_, _ = m.probeNow(ctx)
		ticker := time.NewTicker(m.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.probeNow(ctx)
			}
		}
	}()
}

func (m *Monitor) stop() {
	m.mu.RLock()
	cancel := m.cancel
	m.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *Monitor) triggerAsyncProbe() {
	m.mu.RLock()
	ctx := m.bgCtx
	m.mu.RUnlock()
	if ctx == nil {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		_, _ = m.probeNow(ctx)
	}()
}

// probeNow runs one concurrent probe cycle across all configured targets.
// Rate-limited to at most 1 concurrent execution via TryLock.
func (m *Monitor) probeNow(parent context.Context) (MonitorSnapshot, bool) {
	if !m.probeMu.TryLock() {
		return MonitorSnapshot{}, false
	}
	defer m.probeMu.Unlock()

	m.mu.RLock()
	cfgs := make([]MonitorTarget, len(m.targets))
	for i, st := range m.targets {
		cfgs[i] = st.cfg
	}
	m.mu.RUnlock()

	type probeOutcome struct {
		addr   string
		sample ProbeSample
	}
	outcomes := make([]probeOutcome, len(cfgs))
	ts := m.nowFn()
	tsMS := ts.UnixMilli()

	var wg sync.WaitGroup
	for i, cfg := range cfgs {
		wg.Add(1)
		go func(idx int, t MonitorTarget) {
			defer wg.Done()
			pCtx, cancel := context.WithTimeout(parent, m.timeout)
			defer cancel()
			start := time.Now()
			err := m.dialFn(pCtx, t.Address)
			ms := float64(time.Since(start)) / float64(time.Millisecond)
			if err != nil {
				outcomes[idx] = probeOutcome{
					addr:   t.Address,
					sample: ProbeSample{T: tsMS, MS: 0, OK: false},
				}
				return
			}
			outcomes[idx] = probeOutcome{
				addr:   t.Address,
				sample: ProbeSample{T: tsMS, MS: round2(ms), OK: true},
			}
		}(i, cfg)
	}
	wg.Wait()

	// Avoid recording cancelled shutdown probes.
	if parent.Err() != nil {
		return m.snapshot(), true
	}

	okCount := 0
	parts := make([]string, 0, len(cfgs))
	m.mu.Lock()
	byAddr := make(map[string]*targetState, len(m.targets))
	for _, st := range m.targets {
		byAddr[st.cfg.Address] = st
	}
	for i, out := range outcomes {
		if out.sample.OK {
			okCount++
			parts = append(parts, fmt.Sprintf("%s=%.1fms", cfgs[i].ID, out.sample.MS))
		} else {
			parts = append(parts, fmt.Sprintf("%s=超时", cfgs[i].ID))
		}
		st, exists := byAddr[out.addr]
		if !exists {
			continue
		}
		if len(st.samples) >= maxProbeSamples {
			copy(st.samples, st.samples[1:])
			st.samples[len(st.samples)-1] = out.sample
		} else {
			st.samples = append(st.samples, out.sample)
		}
	}
	m.updatedAt = ts
	cb := m.onProbe
	m.mu.Unlock()

	if cb != nil {
		cb()
	}
	m.logger.Printf("链路探测完成: 在线 %d/%d (%s)", okCount, len(cfgs), strings.Join(parts, " "))
	return m.snapshot(), true
}

func (m *Monitor) saveTargets(in []MonitorTarget) (MonitorSnapshot, int, error) {
	norm, err := validateTargets(in)
	if err != nil {
		return MonitorSnapshot{}, http.StatusBadRequest, err
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return MonitorSnapshot{}, http.StatusInternalServerError, errors.New("无法创建配置目录")
	}
	free, err := m.freeSpaceFn(m.dataDir)
	if err != nil {
		return MonitorSnapshot{}, http.StatusInternalServerError, errors.New("检查可用闪存空间失败")
	}
	if free < flashFloorBytes+flashMarginBytes {
		return MonitorSnapshot{}, http.StatusInsufficientStorage, errors.New("闪存可用空间不足 2.5 MiB 安全底线，已拒绝写入")
	}
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return MonitorSnapshot{}, http.StatusInternalServerError, errors.New("序列化监控目标失败")
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(filepath.Join(m.dataDir, targetsFileName), raw, 0o600); err != nil {
		return MonitorSnapshot{}, http.StatusInternalServerError, errors.New("保存监控目标失败")
	}

	m.mu.Lock()
	existing := make(map[string][]ProbeSample, len(m.targets))
	for _, st := range m.targets {
		existing[st.cfg.Address] = st.samples
	}
	next := make([]*targetState, len(norm))
	for i, cfg := range norm {
		samples := existing[cfg.Address]
		if samples == nil {
			samples = make([]ProbeSample, 0, maxProbeSamples)
		}
		next[i] = &targetState{cfg: cfg, samples: samples}
	}
	m.targets = next
	m.mu.Unlock()

	m.logger.Printf("监控目标已更新: 共 %d 项", len(norm))
	return m.snapshot(), http.StatusOK, nil
}

func (m *Monitor) snapshot() MonitorSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()

	snap := MonitorSnapshot{
		IntervalS:  int(m.interval / time.Second),
		MaxSamples: maxProbeSamples,
		Targets:    make([]TargetStatus, 0, len(m.targets)),
	}
	if !m.updatedAt.IsZero() {
		snap.UpdatedAt = m.updatedAt.Format(time.RFC3339)
	}
	for _, st := range m.targets {
		snap.Targets = append(snap.Targets, computeTargetStatus(st.cfg, st.samples))
	}
	return snap
}

func computeTargetStatus(cfg MonitorTarget, samples []ProbeSample) TargetStatus {
	series := make([]ProbeSample, len(samples))
	copy(series, samples)

	ts := TargetStatus{
		ID:         cfg.ID,
		Name:       cfg.Name,
		Address:    cfg.Address,
		TotalCount: len(series),
		Series:     series,
	}
	if len(series) == 0 {
		return ts
	}
	last := series[len(series)-1]
	ts.LatestOK = last.OK
	ts.LatestMS = last.MS

	okVals := make([]float64, 0, len(series))
	var sum float64
	for _, s := range series {
		if s.OK {
			okVals = append(okVals, s.MS)
			sum += s.MS
		}
	}
	ts.OKCount = len(okVals)
	ts.LossPct = round1(float64(ts.TotalCount-ts.OKCount) * 100.0 / float64(ts.TotalCount))
	if len(okVals) > 0 {
		slices.Sort(okVals)
		ts.MinMS = round2(okVals[0])
		ts.MaxMS = round2(okVals[len(okVals)-1])
		ts.AvgMS = round2(sum / float64(len(okVals)))
		p95Idx := int(math.Ceil(0.95*float64(len(okVals)))) - 1
		if p95Idx < 0 {
			p95Idx = 0
		}
		if p95Idx >= len(okVals) {
			p95Idx = len(okVals) - 1
		}
		ts.P95MS = round2(okVals[p95Idx])
	}
	return ts
}

func fsFreeBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

func writeFileAtomic(dst string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".targets-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
