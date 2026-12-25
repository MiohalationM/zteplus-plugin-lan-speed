package applet

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLoopbackDNSPortNum = 1054
	loopbackDNSTimeout        = 3 * time.Second
)

type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func loopbackDNSPort() int {
	v := strings.TrimSpace(os.Getenv("RPKG_DNS_PORT"))
	if p, err := strconv.Atoi(v); err == nil && p >= 1 && p <= 65535 {
		return p
	}
	return defaultLoopbackDNSPortNum
}

func loopbackDNSAddr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(loopbackDNSPort()))
}

func isLiteralOrLocalHost(host string) bool {
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil
}

// dialTCPWithLoopbackDNSFallback dials addr using primaryDial first.
// On cold boot when /etc/resolv.conf points to an unavailable resolver (e.g. [::1]:53),
// hostname monitor targets fall back to ZTEPlus's local loopback DNS (127.0.0.1:$RPKG_DNS_PORT, default 1054).
func dialTCPWithLoopbackDNSFallback(ctx context.Context, addr string, timeout time.Duration, primaryDial dialContextFunc, dnsAddr string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	if primaryDial == nil {
		primaryDial = func(dctx context.Context, network, target string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			return d.DialContext(dctx, network, target)
		}
	}
	conn, primaryErr := primaryDial(ctx, "tcp", addr)
	if primaryErr == nil {
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, primaryErr
	}
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || host == "" || isLiteralOrLocalHost(host) || strings.TrimSpace(dnsAddr) == "" {
		return nil, primaryErr
	}

	dnsTimeout := min(timeout, loopbackDNSTimeout)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(rctx context.Context, rnet, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: dnsTimeout}
			switch rnet {
			case "tcp", "tcp4", "tcp6":
				rnet = "tcp4"
			default:
				rnet = "udp4"
			}
			return d.DialContext(rctx, rnet, dnsAddr)
		},
	}

	lookupCtx, cancel := context.WithTimeout(ctx, dnsTimeout)
	ips, lookupErr := resolver.LookupIPAddr(lookupCtx, host)
	cancel()
	if lookupErr != nil || len(ips) == 0 {
		if lookupErr != nil {
			return nil, fmt.Errorf("%w (loopback DNS %s lookup failed: %v)", primaryErr, dnsAddr, lookupErr)
		}
		return nil, fmt.Errorf("%w (loopback DNS %s returned no addresses)", primaryErr, dnsAddr)
	}

	var (
		d       = net.Dialer{Timeout: timeout}
		lastErr error
	)
	for _, ip := range ips {
		if ctx.Err() != nil {
			break
		}
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("%w (loopback DNS %s fallback dial failed: %v)", primaryErr, dnsAddr, lastErr)
	}
	return nil, primaryErr
}
