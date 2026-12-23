// Command lan-speed provides an in-memory LAN speed test engine and lightweight
// TCP link quality monitor packaged as a ZTEPlus RPKG v1 plugin.
package main

import (
	"context"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed web/*
var webFS embed.FS

const (
	noiseBufSize     = 256 * 1024       // 256 KiB reusable incompressible slice
	defaultDLBytes   = 4 * 1024 * 1024  // 4 MiB default download stream
	minDLBytes       = 64 * 1024        // 64 KiB minimum download stream
	maxDLBytes       = 16 * 1024 * 1024 // 16 MiB maximum download stream
	maxULBytes       = 16 * 1024 * 1024 // 16 MiB maximum upload stream
	maxConcurrentIO  = 4                // bounded concurrent DL/UL streams
	discardChunkSize = 64 * 1024        // 64 KiB pooled upload read buffer
	maxResultEntries = 20               // pure RAM ring capacity
	maxLocationRunes = 32               // max location label length
	maxResultBody    = 8 * 1024         // 8 KiB cap for POST /api/results
	maxMetricValue   = 100000.0         // sanity bound for Mbps / ms
)

// SpeedResult represents a single speed test run stored strictly in RAM.
type SpeedResult struct {
	ID       int64   `json:"id"`
	Time     string  `json:"time"`
	Location string  `json:"location"`
	ClientIP string  `json:"client_ip"`
	PingMS   float64 `json:"ping_ms"`
	JitterMS float64 `json:"jitter_ms"`
	DownMbps float64 `json:"down_mbps"`
	UpMbps   float64 `json:"up_mbps"`
}

type speedServer struct {
	startedAt time.Time
	logger    *log.Logger
	noise     []byte
	streamSem chan struct{}
	bufPool   sync.Pool

	resMu   sync.Mutex
	nextID  int64
	results []SpeedResult

	monitor *Monitor
	nowFn   func() time.Time
}

func newSpeedServer(dataDir string, logger *log.Logger, opts monitorOptions) (*speedServer, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	mon, err := newMonitor(dataDir, logger, opts)
	if err != nil {
		return nil, err
	}
	s := &speedServer{
		startedAt: time.Now(),
		logger:    logger,
		noise:     generateNoise(noiseBufSize),
		streamSem: make(chan struct{}, maxConcurrentIO),
		results:   make([]SpeedResult, 0, maxResultEntries),
		monitor:   mon,
		nowFn:     time.Now,
	}
	s.bufPool.New = func() any {
		b := make([]byte, discardChunkSize)
		return &b
	}
	return s, nil
}

// generateNoise builds a deterministic, incompressible pseudo-random byte slice
// once at startup using xorshift64*.
func generateNoise(size int) []byte {
	buf := make([]byte, size)
	var x uint64 = 0x9e3779b97f4a7c15
	i := 0
	for ; i+8 <= len(buf); i += 8 {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		binary.LittleEndian.PutUint64(buf[i:i+8], x*0x2545f4914f6cdd1d)
	}
	if i < len(buf) {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		var tail [8]byte
		binary.LittleEndian.PutUint64(tail[:], x*0x2545f4914f6cdd1d)
		copy(buf[i:], tail[:])
	}
	return buf
}

func (s *speedServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleStatic)
	mux.HandleFunc("/index.html", s.handleStatic)
	mux.HandleFunc("/style.css", s.handleStatic)
	mux.HandleFunc("/app.js", s.handleStatic)

	mux.HandleFunc("/api/ping", s.handlePing)
	mux.HandleFunc("/api/download", s.handleDownload)
	mux.HandleFunc("/api/upload", s.handleUpload)
	mux.HandleFunc("/api/results", s.handleResults)
	mux.HandleFunc("/api/monitor", s.handleMonitor)
	mux.HandleFunc("/api/monitor/probe", s.handleMonitorProbe)
	mux.HandleFunc("/api/monitor/targets", s.handleMonitorTargets)
	mux.HandleFunc("/api/status", s.handleStatus)
	return mux
}

func (s *speedServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	var assetPath, contentType string
	switch r.URL.Path {
	case "/", "/index.html":
		assetPath = "web/index.html"
		contentType = "text/html; charset=utf-8"
	case "/style.css":
		assetPath = "web/style.css"
		contentType = "text/css; charset=utf-8"
	case "/app.js":
		assetPath = "web/app.js"
		contentType = "application/javascript; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	data, err := webFS.ReadFile(assetPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (s *speedServer) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNoContent)
}

func (s *speedServer) acquireStream() bool {
	select {
	case s.streamSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *speedServer) releaseStream() {
	<-s.streamSem
}

func (s *speedServer) activeStreams() int {
	return len(s.streamSem)
}

func (s *speedServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	total := defaultDLBytes
	if raw := strings.TrimSpace(r.URL.Query().Get("bytes")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "无效的 bytes 参数")
			return
		}
		if n < minDLBytes {
			n = minDLBytes
		}
		if n > maxDLBytes {
			n = maxDLBytes
		}
		total = n
	}
	if !s.acquireStream() {
		writeJSONError(w, http.StatusTooManyRequests, "测速并发已满，请稍候重试")
		return
	}
	defer s.releaseStream()

	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.Itoa(total))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	rem := total
	for rem > 0 {
		chunk := s.noise
		if rem < len(chunk) {
			chunk = chunk[:rem]
		}
		n, err := w.Write(chunk)
		if err != nil {
			return
		}
		rem -= n
	}
}

func (s *speedServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	if !s.acquireStream() {
		writeJSONError(w, http.StatusTooManyRequests, "测速并发已满，请稍候重试")
		return
	}
	defer s.releaseStream()

	body := http.MaxBytesReader(w, r.Body, maxULBytes)
	defer body.Close()

	bp := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bp)
	buf := *bp

	start := time.Now()
	var total int64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			total += int64(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeJSONError(w, http.StatusRequestEntityTooLarge, "单次上传超过 16 MiB 上限")
				return
			}
			writeJSONError(w, http.StatusBadRequest, "读取上传数据失败")
			return
		}
	}
	elapsed := time.Since(start)
	durationMS := float64(elapsed) / float64(time.Millisecond)
	mbps := 0.0
	if elapsed > 0 && total > 0 {
		mbps = float64(total) * 8.0 / elapsed.Seconds() / 1_000_000.0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bytes":       total,
		"duration_ms": round2(durationMS),
		"mbps":        round2(mbps),
	})
}

func (s *speedServer) handleResults(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"items": s.listResults()})
	case http.MethodPost:
		s.postResult(w, r)
	case http.MethodDelete:
		s.resMu.Lock()
		s.results = make([]SpeedResult, 0, maxResultEntries)
		s.resMu.Unlock()
		s.logger.Printf("已清空内存测速记录")
		writeJSON(w, http.StatusOK, map[string]any{"items": []SpeedResult{}})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
	}
}

func (s *speedServer) postResult(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, maxResultBody)
	defer body.Close()
	var in struct {
		Location string  `json:"location"`
		PingMS   float64 `json:"ping_ms"`
		JitterMS float64 `json:"jitter_ms"`
		DownMbps float64 `json:"down_mbps"`
		UpMbps   float64 `json:"up_mbps"`
	}
	if err := json.NewDecoder(body).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "测速结果格式无效")
		return
	}
	if !validMetric(in.PingMS, 60000) || !validMetric(in.JitterMS, 60000) ||
		!validMetric(in.DownMbps, maxMetricValue) || !validMetric(in.UpMbps, maxMetricValue) {
		writeJSONError(w, http.StatusBadRequest, "测速数值超出合法范围")
		return
	}
	if in.PingMS == 0 && in.JitterMS == 0 && in.DownMbps == 0 && in.UpMbps == 0 {
		writeJSONError(w, http.StatusBadRequest, "测速数据不能为空")
		return
	}
	loc := sanitizeLabel(in.Location, maxLocationRunes)
	if loc == "" {
		loc = "未标注位置"
	}
	item := SpeedResult{
		Time:     s.nowFn().Format(time.RFC3339),
		Location: loc,
		ClientIP: extractClientIP(r),
		PingMS:   round2(in.PingMS),
		JitterMS: round2(in.JitterMS),
		DownMbps: round2(in.DownMbps),
		UpMbps:   round2(in.UpMbps),
	}
	s.resMu.Lock()
	s.nextID++
	item.ID = s.nextID
	if len(s.results) >= maxResultEntries {
		next := make([]SpeedResult, maxResultEntries)
		next[0] = item
		copy(next[1:], s.results[:maxResultEntries-1])
		s.results = next
	} else {
		next := make([]SpeedResult, len(s.results)+1)
		next[0] = item
		copy(next[1:], s.results)
		s.results = next
	}
	s.resMu.Unlock()

	s.logger.Printf("测速记录已保存: 位置=%s 下行=%.1fMbps 上行=%.1fMbps 延迟=%.1fms 抖动=%.1fms",
		item.Location, item.DownMbps, item.UpMbps, item.PingMS, item.JitterMS)
	writeJSON(w, http.StatusCreated, item)
}

func (s *speedServer) listResults() []SpeedResult {
	s.resMu.Lock()
	defer s.resMu.Unlock()
	out := make([]SpeedResult, len(s.results))
	copy(out, s.results)
	return out
}

func (s *speedServer) latestResult() *SpeedResult {
	s.resMu.Lock()
	defer s.resMu.Unlock()
	if len(s.results) == 0 {
		return nil
	}
	cp := s.results[0]
	return &cp
}

func (s *speedServer) handleMonitor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	writeJSON(w, http.StatusOK, s.monitor.snapshot())
}

func (s *speedServer) handleMonitorProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	snap, ok := s.monitor.probeNow(r.Context())
	if !ok {
		writeJSONError(w, http.StatusTooManyRequests, "延迟探测正在进行中，请稍候重试")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *speedServer) handleMonitorTargets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxTargetsBody)
	defer body.Close()
	var req struct {
		Targets []MonitorTarget `json:"targets"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "监控目标 JSON 格式无效")
		return
	}
	snap, status, err := s.monitor.saveTargets(req.Targets)
	if err != nil {
		writeJSONError(w, status, err.Error())
		return
	}
	s.monitor.triggerAsyncProbe()
	writeJSON(w, http.StatusOK, snap)
}

func (s *speedServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "不支持的请求方法")
		return
	}
	res := s.listResults()
	var latest *SpeedResult
	if len(res) > 0 {
		cp := res[0]
		latest = &cp
	}
	snap := s.monitor.snapshot()
	onlineCount := 0
	var lossSum float64
	for _, t := range snap.Targets {
		if t.LatestOK {
			onlineCount++
		}
		lossSum += t.LossPct
	}
	avgLoss := 0.0
	if len(snap.Targets) > 0 {
		avgLoss = round1(lossSum / float64(len(snap.Targets)))
	}
	uptime := int64(time.Since(s.startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"uptime_s":       uptime,
		"active_streams": s.activeStreams(),
		"result_count":   len(res),
		"latest_result":  latest,
		"monitor": map[string]any{
			"interval_s":   snap.IntervalS,
			"target_count": len(snap.Targets),
			"online_count": onlineCount,
			"avg_loss_pct": avgLoss,
			"updated_at":   snap.UpdatedAt,
		},
	})
}

func validMetric(v, max float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= max
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func sanitizeLabel(s string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsControl(r) {
			continue
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	out := strings.TrimSpace(b.String())
	if !utf8.ValidString(out) {
		return ""
	}
	return out
}

func extractClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(strings.TrimSpace(host)); ip != nil {
		return ip.String()
	}
	return strings.TrimSpace(host)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func runProbeCLI(listen string) error {
	client := &http.Client{
		Timeout:   12 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+listen+"/api/monitor/probe", strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var snap MonitorSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		fmt.Println(strings.TrimSpace(string(body)))
		return nil
	}
	parts := make([]string, 0, len(snap.Targets))
	for _, t := range snap.Targets {
		if t.LatestOK {
			parts = append(parts, fmt.Sprintf("%s %.1fms", t.Name, t.LatestMS))
		} else {
			parts = append(parts, fmt.Sprintf("%s 不可达", t.Name))
		}
	}
	fmt.Printf("延迟探测完成：%s\n", strings.Join(parts, " | "))
	return nil
}

func main() {
	defaultData := strings.TrimSpace(os.Getenv("RPKG_DATA_DIR"))
	if defaultData == "" {
		defaultData = "."
	}
	listen := flag.String("listen", "127.0.0.1:9110", "HTTP listen address")
	dataDir := flag.String("data-dir", defaultData, "persistent directory for targets.json")
	probeNow := flag.Bool("probe", false, "trigger an immediate monitor probe against the running daemon and exit")
	flag.Parse()

	if *probeNow {
		if err := runProbeCLI(*listen); err != nil {
			fmt.Fprintf(os.Stderr, "lan-speed: 立即测延迟失败: %v\n", err)
			os.Exit(1)
		}
		return
	}

	logger := log.New(os.Stdout, "[lan-speed] ", log.LstdFlags)
	srvApp, err := newSpeedServer(*dataDir, logger, monitorOptions{})
	if err != nil {
		logger.Fatalf("初始化失败: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	srvApp.monitor.start(ctx)

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srvApp.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		logger.Fatalf("监听 %s 失败: %v", *listen, err)
	}
	logger.Printf("内网测速与链路监控已启动: listen=%s data_dir=%s targets=%d",
		ln.Addr().String(), *dataDir, srvApp.monitor.targetCount())

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		logger.Printf("内网测速与链路监控正在退出")
	case err := <-errCh:
		logger.Printf("HTTP 服务异常退出: %v", err)
		stop()
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
	srvApp.monitor.stop()
	fmt.Println("[lan-speed] 已安全停止")
}
