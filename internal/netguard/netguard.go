package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const defaultDialTimeout = 10 * time.Second

// ErrDisallowedIP is returned when an outbound connection attempts to dial
// a loopback, private, link-local, or otherwise non-public IP address.
var ErrDisallowedIP = errors.New("blocked connection to non-public IP address")

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fec0::/10"),
}

// Resolver resolves hostnames into IP addresses.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// TransportOptions configures a socket-guarded http.Transport.
type TransportOptions struct {
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	IdleConnTimeout       time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	DialTimeout           time.Duration
	Resolver              Resolver
	DialContext           func(ctx context.Context, network, addr string) (net.Conn, error)
}

// IsPublicIP reports whether addr is a globally routable public IP address.
func IsPublicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		!addr.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// NewSafeTransport creates an http.Transport whose DialContext resolves
// hostnames up front, verifies every returned IP is globally routable, and
// dials the validated literal IP directly to prevent DNS-rebinding TOCTOU.
func NewSafeTransport(opts TransportOptions) *http.Transport {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}

	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	baseDial := opts.DialContext
	if baseDial == nil {
		dialer := &net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}
		baseDial = dialer.DialContext
	}

	safeDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}

		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			ip = ip.Unmap()
			if !IsPublicIP(ip) {
				return nil, fmt.Errorf("%w: %s", ErrDisallowedIP, ip)
			}
			return baseDial(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: host %s resolved to no IP addresses", ErrDisallowedIP, host)
		}

		validated := make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			unmapped := ip.Unmap()
			if !IsPublicIP(unmapped) {
				return nil, fmt.Errorf("%w: host %s resolved to %s", ErrDisallowedIP, host, unmapped)
			}
			validated = append(validated, unmapped)
		}

		var lastErr error
		for _, ip := range validated {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			conn, dialErr := baseDial(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}

	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          opts.MaxIdleConns,
		MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
		IdleConnTimeout:       opts.IdleConnTimeout,
		TLSHandshakeTimeout:   opts.TLSHandshakeTimeout,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
	}
}
