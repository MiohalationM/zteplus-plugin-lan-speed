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
	maxPrimaryDialBudget      = 1 * time.Second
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

func ipMatchesNetwork(ip net.IP, network string) bool {
	switch network {
	case "tcp4":
		return ip.To4() != nil
	case "tcp6":
		return ip.To4() == nil && ip.To16() != nil
	default:
		return true
	}
}

func remainingBudget(ctx context.Context, fallback time.Duration) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		return time.Until(dl)
	}
	return fallback
}

// dialTCPWithLoopbackDNSFallback dials addr using primaryDial first.
// On cold boot when /etc/resolv.conf points to an unavailable or silently hanging resolver
// (e.g. [::1]:53 or blackholed UDP:53), primary lookup is bounded to min(remaining/2, 1s) so
// hostname monitor targets fall back to ZTEPlus's local loopback DNS (127.0.0.1:$RPKG_DNS_PORT, default 1054).
func dialTCPWithLoopbackDNSFallback(ctx context.Context, network, addr string, timeout time.Duration, primaryDial dialContextFunc, dnsAddr string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	if primaryDial == nil {
		primaryDial = func(dctx context.Context, dnet, target string) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			return d.DialContext(dctx, dnet, target)
		}
	}
	host, port, splitErr := net.SplitHostPort(addr)
	canFallback := splitErr == nil && host != "" && !isLiteralOrLocalHost(host) && strings.TrimSpace(dnsAddr) != ""

	var (
		conn       net.Conn
		primaryErr error
	)
	if canFallback {
		rem := remainingBudget(ctx, timeout)
		if rem <= 0 {
			return nil, context.DeadlineExceeded
		}
		primaryBudget := min(rem/2, maxPrimaryDialBudget)
		if primaryBudget <= 0 {
			primaryBudget = rem
		}
		primaryCtx, primaryCancel := context.WithTimeout(ctx, primaryBudget)
		conn, primaryErr = primaryDial(primaryCtx, network, addr)
		primaryCancel()
	} else {
		conn, primaryErr = primaryDial(ctx, network, addr)
	}
	if primaryErr == nil {
		return conn, nil
	}
	if !canFallback || ctx.Err() != nil {
		return nil, primaryErr
	}

	rem := remainingBudget(ctx, timeout)
	if rem <= 0 {
		return nil, primaryErr
	}
	dnsBudget := min(rem/2, loopbackDNSTimeout)
	if dnsBudget <= 0 {
		dnsBudget = rem
	}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(rctx context.Context, rnet, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: dnsBudget}
			switch rnet {
			case "tcp", "tcp4", "tcp6":
				rnet = "tcp4"
			default:
				rnet = "udp4"
			}
			return d.DialContext(rctx, rnet, dnsAddr)
		},
	}

	lookupCtx, cancel := context.WithTimeout(ctx, dnsBudget)
	ips, lookupErr := resolver.LookupIPAddr(lookupCtx, host)
	cancel()
	if lookupErr != nil || len(ips) == 0 {
		if lookupErr != nil {
			return nil, fmt.Errorf("%w (loopback DNS %s lookup failed: %v)", primaryErr, dnsAddr, lookupErr)
		}
		return nil, fmt.Errorf("%w (loopback DNS %s returned no addresses)", primaryErr, dnsAddr)
	}

	matching := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		if ipMatchesNetwork(ip.IP, network) {
			matching = append(matching, ip)
		}
	}
	if len(matching) == 0 {
		return nil, fmt.Errorf("%w (loopback DNS %s returned no compatible addresses for %s)", primaryErr, dnsAddr, network)
	}

	var (
		d       net.Dialer
		lastErr error
	)
	for i, ip := range matching {
		if ctx.Err() != nil {
			break
		}
		rem = remainingBudget(ctx, timeout)
		if rem <= 0 {
			lastErr = context.DeadlineExceeded
			break
		}
		left := time.Duration(len(matching) - i)
		attemptBudget := min(timeout, rem/left)
		if attemptBudget <= 0 {
			attemptBudget = rem
		}
		dialCtx, dialCancel := context.WithTimeout(ctx, attemptBudget)
		c, err := d.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
		dialCancel()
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
