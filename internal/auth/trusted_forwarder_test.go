package auth

// The trusted-forwarder decision is the boundary that decides whether a peer's
// X-Forwarded-* headers are believed. Each deny path gets a test so flipping it
// cannot silently start trusting a spoofed origin.

import (
	"net"
	"net/http/httptest"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", s, err)
	}
	return n
}

func TestTrustedForwarder(t *testing.T) {
	trusted := mustCIDR(t, "10.0.0.0/8")
	cases := []struct {
		name    string
		proxies []*net.IPNet
		remote  string
		want    bool
	}{
		{"empty trust set trusts nobody", nil, "10.1.2.3:999", false},
		{"peer is not an IP", []*net.IPNet{trusted}, "unix-socket", false},
		{"trusted proxy", []*net.IPNet{trusted}, "10.1.2.3:999", true},
		{"untrusted peer", []*net.IPNet{trusted}, "192.168.1.5:999", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm := &SessionManager{trustedProxies: tc.proxies}
			r := httptest.NewRequest("GET", "http://example.com/", nil)
			r.RemoteAddr = tc.remote
			if got := sm.trustedForwarder(r); got != tc.want {
				t.Errorf("trustedForwarder(%q) = %v, want %v", tc.remote, got, tc.want)
			}
		})
	}
}
