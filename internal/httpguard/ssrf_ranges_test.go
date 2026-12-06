// The private-address table and the redirect discipline shared by the base
// URL guard and the runtime redirect guard.
//
//   - CGNAT 100.64.0.0/10 hosts Alibaba Cloud's metadata service;
//     192.0.0.0/24, 198.18.0.0/15, 240.0.0.0/4 and IPv6 site-local
//     fec0::/10 are the same class of non-routable-but-real targets the
//     two stdlib classifiers do not cover.
//   - a client whose own CheckRedirect replaces the default policy loses
//     the default's 10-redirect cap: a redirect loop would be followed (or
//     held) indefinitely on the streaming client, which has no total
//     timeout.
package httpguard

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsPrivateAddr_NonRoutableClasses(t *testing.T) {
	cases := map[string]string{
		"100.64.0.1":     "CGNAT (cloud metadata hosts this)",
		"100.100.100.2":  "CGNAT upper edge",
		"192.0.0.2":      "IETF protocol assignments",
		"198.18.0.1":     "benchmarking range",
		"198.19.255.254": "benchmarking upper edge",
		"240.0.0.1":      "reserved class E",
		"fec0::1":        "IPv6 site-local (deprecated but routed)",
	}
	for ip, why := range cases {
		if !IsPrivateAddr(net.ParseIP(ip)) {
			t.Errorf("%s (%s) not classified private", ip, why)
		}
	}
	// The public side must stay public.
	for _, pub := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111"} {
		if IsPrivateAddr(net.ParseIP(pub)) {
			t.Errorf("%s wrongly classified private", pub)
		}
	}
}

func TestFollowGuard_StopsAfterTenRedirects(t *testing.T) {
	// The unit-level cap: followGuard replaces Go's default CheckRedirect
	// policy, which owns the 10-redirect stop when no custom function is
	// set — the guard must carry the cap with it.
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = req.Clone(context.Background())
	}
	if err := followGuard(req, via); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("followGuard(10 vias) = %v, want the redirect-cap error", err)
	}
	if err := followGuard(req, via[:9]); err != nil {
		// A loopback target would refuse on its own merits; use a public
		// target so a success here measures the cap, not the guard.
		if !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("follоwGuard(9 vias) = %v, want either a pass-through or a location refusal", err)
		}
	}
}
