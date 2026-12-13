package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

type stubResolver struct {
	ips []netip.Addr
	err error
}

func (s stubResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.ips, nil
}

func TestIsPublicIP(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"1.1.1.1", true},
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"2606:4700:4700::1111", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},
		{"127.255.255.254", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"::ffff:10.0.0.1", false},
		{"::ffff:169.254.169.254", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"fe80::1", false},
		{"100.64.0.1", false},
		{"100.127.255.254", false},
		{"fd00::1", false},
		{"fc00::1", false},
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"::", false},
		{"192.0.0.1", false},
		{"192.0.2.1", false},
		{"198.18.0.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},
		{"100::1", false},
		{"2001:db8::1", false},
		{"fec0::1", false},
		{"ff02::1", false},
	}

	if IsPublicIP(netip.Addr{}) {
		t.Error("zero netip.Addr should not be public")
	}

	for _, tc := range cases {
		addr := netip.MustParseAddr(tc.raw)
		if got := IsPublicIP(addr); got != tc.want {
			t.Errorf("IsPublicIP(%s) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestNewSafeTransportBlocksLoopbackServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := &http.Client{
		Transport: NewSafeTransport(TransportOptions{}),
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrDisallowedIP) {
		t.Fatalf("expected ErrDisallowedIP for loopback server, got %v", err)
	}
}

func TestNewSafeTransportBlocksDisallowedResolvedIP(t *testing.T) {
	dialCalled := false
	tr := NewSafeTransport(TransportOptions{
		Resolver: stubResolver{
			ips: []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("169.254.169.254"),
			},
		},
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("dial should not be called")
		},
	})

	_, err := tr.DialContext(context.Background(), "tcp", "evil.fxtwitter.com:443")
	if !errors.Is(err, ErrDisallowedIP) {
		t.Fatalf("expected ErrDisallowedIP, got %v", err)
	}
	if dialCalled {
		t.Fatal("base DialContext must not be called when any resolved IP is non-public")
	}
}

func TestNewSafeTransportDialsValidatedLiteralIPWithFallback(t *testing.T) {
	var dialed []string
	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()

	tr := NewSafeTransport(TransportOptions{
		Resolver: stubResolver{
			ips: []netip.Addr{
				netip.MustParseAddr("1.1.1.1"),
				netip.MustParseAddr("93.184.216.34"),
			},
		},
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			if addr == "1.1.1.1:443" {
				return nil, errors.New("first ip failed")
			}
			return c1, nil
		},
	})

	conn, err := tr.DialContext(context.Background(), "tcp", "pbs.twimg.com:443")
	if err != nil {
		t.Fatalf("DialContext returned unexpected error: %v", err)
	}
	if conn != c1 {
		t.Fatalf("unexpected conn: %v", conn)
	}
	if len(dialed) != 2 || dialed[0] != "1.1.1.1:443" || dialed[1] != "93.184.216.34:443" {
		t.Fatalf("expected literal IP dials, got %v", dialed)
	}
}

func TestNewSafeTransportEmptyDNSAndInvalidAddress(t *testing.T) {
	tr := NewSafeTransport(TransportOptions{
		Resolver: stubResolver{ips: nil},
	})
	if _, err := tr.DialContext(context.Background(), "tcp", "empty.twimg.com:443"); !errors.Is(err, ErrDisallowedIP) {
		t.Fatalf("expected ErrDisallowedIP for empty DNS answer, got %v", err)
	}
	if _, err := tr.DialContext(context.Background(), "tcp", "missing-port"); err == nil {
		t.Fatal("expected error for invalid dial address without port")
	}
}
