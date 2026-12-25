package applet

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func startMockDNSServer(t *testing.T, answers map[string]net.IP) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock dns: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var queries atomic.Int32
	go func() {
		buf := make([]byte, 512)
		for {
			n, peer, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			queries.Add(1)
			pkt := buf[:n]
			if len(pkt) < 12 {
				continue
			}
			name, end, ok := parseTestQName(pkt, 12)
			if !ok || end+4 > len(pkt) {
				continue
			}
			qtype := binary.BigEndian.Uint16(pkt[end : end+2])
			qEnd := end + 4
			resp := make([]byte, 0, qEnd+16)
			resp = append(resp, pkt[:2]...)
			resp = append(resp, 0x81, 0x80)
			resp = append(resp, 0x00, 0x01)
			var ip4 net.IP
			if qtype == 1 {
				if ip := answers[name]; ip != nil {
					ip4 = ip.To4()
				}
			}
			if ip4 != nil {
				resp = append(resp, 0x00, 0x01)
			} else {
				resp = append(resp, 0x00, 0x00)
			}
			resp = append(resp, 0x00, 0x00, 0x00, 0x00)
			resp = append(resp, pkt[12:qEnd]...)
			if ip4 != nil {
				resp = append(resp, 0xc0, 0x0c)
				resp = append(resp, 0x00, 0x01, 0x00, 0x01)
				resp = append(resp, 0x00, 0x00, 0x00, 0x3c)
				resp = append(resp, 0x00, 0x04)
				resp = append(resp, ip4...)
			}
			_, _ = pc.WriteTo(resp, peer)
		}
	}()
	return pc.LocalAddr().String(), &queries
}

func parseTestQName(pkt []byte, off int) (string, int, bool) {
	var out []byte
	for {
		if off >= len(pkt) {
			return "", 0, false
		}
		l := int(pkt[off])
		off++
		if l == 0 {
			return string(out), off, true
		}
		if off+l > len(pkt) {
			return "", 0, false
		}
		if len(out) > 0 {
			out = append(out, '.')
		}
		out = append(out, pkt[off:off+l]...)
		off += l
	}
}

func TestLoopbackDNSPortEnv(t *testing.T) {
	t.Setenv("RPKG_DNS_PORT", "")
	if got := loopbackDNSPort(); got != defaultLoopbackDNSPortNum {
		t.Fatalf("empty RPKG_DNS_PORT = %d, want %d", got, defaultLoopbackDNSPortNum)
	}
	t.Setenv("RPKG_DNS_PORT", "1154")
	if got := loopbackDNSPort(); got != 1154 {
		t.Fatalf("valid RPKG_DNS_PORT = %d, want 1154", got)
	}
	t.Setenv("RPKG_DNS_PORT", "bad")
	if got := loopbackDNSPort(); got != defaultLoopbackDNSPortNum {
		t.Fatalf("invalid RPKG_DNS_PORT = %d, want %d", got, defaultLoopbackDNSPortNum)
	}
}

func TestDialTCPWithLoopbackDNSFallback(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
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
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	dnsAddr, queries := startMockDNSServer(t, map[string]net.IP{
		"probe.example": net.ParseIP("127.0.0.1"),
	})

	// Primary success skips DNS fallback.
	c, err := dialTCPWithLoopbackDNSFallback(context.Background(), "tcp", ln.Addr().String(), time.Second, nil, dnsAddr)
	if err != nil {
		t.Fatalf("primary dial failed: %v", err)
	}
	_ = c.Close()
	if queries.Load() != 0 {
		t.Fatalf("expected 0 fallback DNS queries on primary success, got %d", queries.Load())
	}

	// Literal IPs and localhost skip fallback.
	for _, skipAddr := range []string{"127.0.0.1:" + port, "[::1]:" + port, "localhost:" + port} {
		before := queries.Load()
		_, err := dialTCPWithLoopbackDNSFallback(context.Background(), "tcp", skipAddr, time.Second, func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("refused")
		}, dnsAddr)
		if err == nil || queries.Load() != before {
			t.Fatalf("expected DNS fallback skipped for %s", skipAddr)
		}
	}

	// Hostname primary failure falls back to loopback DNS and reaches the listener.
	before := queries.Load()
	conn, err := dialTCPWithLoopbackDNSFallback(context.Background(), "tcp4", "probe.example:"+port, 2*time.Second, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("lookup probe.example on [::1]:53: connection refused")
	}, dnsAddr)
	if err != nil {
		t.Fatalf("expected fallback dial to succeed: %v", err)
	}
	_ = conn.Close()
	if queries.Load() <= before {
		t.Fatalf("expected mock DNS to be queried on fallback")
	}

	// Silently hanging primary lookup is bounded to min(remaining/2, 1s) so fallback succeeds within probe deadline.
	hangCtx, hangCancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer hangCancel()
	before = queries.Load()
	start := time.Now()
	conn, err = dialTCPWithLoopbackDNSFallback(hangCtx, "tcp4", "probe.example:"+port, 2*time.Second, func(pctx context.Context, _ string, _ string) (net.Conn, error) {
		<-pctx.Done()
		return nil, pctx.Err()
	}, dnsAddr)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected fallback to succeed after hanging primary lookup: %v (elapsed=%v)", err, elapsed)
	}
	_ = conn.Close()
	if queries.Load() <= before {
		t.Fatalf("expected mock DNS query after primary timeout")
	}
	if elapsed >= 380*time.Millisecond {
		t.Fatalf("expected bounded primary lookup leaving headroom, elapsed=%v", elapsed)
	}

	// Incompatible IP family (tcp6 against IPv4-only answer) fails cleanly.
	_, err = dialTCPWithLoopbackDNSFallback(context.Background(), "tcp6", "probe.example:"+port, time.Second, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("resolver down")
	}, dnsAddr)
	if err == nil {
		t.Fatal("expected tcp6 to reject IPv4-only loopback DNS answer")
	}
}
