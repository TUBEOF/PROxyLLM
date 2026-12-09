// Package httpguard centralizes the SSRF-relevant address classification
// and the guarded HTTP client construction.
//
// Two consumers share one vocabulary:
//
//   - the write path (internal/server/webui) validates operator-supplied
//     provider base URLs once, at config time — DNS-resolving the host and
//     rejecting private targets;
//   - the runtime dial path (provider transports) re-applies the same
//     guarantee on every HTTP redirect: Go's client follows up to 10
//     redirects and re-sends the Authorization header to the redirect
//     target, so an upstream that answers 302 toward the cloud metadata
//     endpoint would otherwise receive the operator's Bearer key.
//
// The package lives directly under internal/ (not inside a provider
// subtree) because both internal/server and internal/tools must import
// it — Go's internal-package rules would hide a deeper location from
// one of the two.
package httpguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

// OptOutEnv is the documented operator opt-out for the private-address
// SSRF guard. Operators behind a proxy mesh that
// legitimately targets private backends set it to "1".
const OptOutEnv = "PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS"

// GuardError marks a refusal issued by the redirect policy (not by the
// network). Callers use errors.As to distinguish "policy refused this
// redirect" from an ordinary transport failure.
type GuardError struct {
	// Location is the redirect target the policy rejected.
	Location string
	// Reason names the private-address class ("loopback", "RFC 1918", …).
	Reason string
}

func (e *GuardError) Error() string {
	return fmt.Sprintf("httpguard: refusing redirect to %s (%s)", e.Location, e.Reason)
}

// IsPrivateAddr reports whether addr is loopback, RFC 1918 private,
// link-local (incl. the cloud metadata endpoint), or otherwise a
// non-routable address class an SSRF should not reach. Shared by the
// write-path base-URL guard and the runtime redirect guard so the two
// never drift apart.
func IsPrivateAddr(addr net.IP) bool {
	return addr.IsLoopback() ||
		addr.IsPrivate() || // RFC 1918 (10/8, 172.16/12, 192.168/16)
		addr.IsLinkLocalUnicast() || // 169.254.0.0/16 incl. 169.254.169.254
		addr.IsLinkLocalMulticast() ||
		addr.IsUnspecified() ||
		// The stdlib classifiers miss these non-routable-but-real ranges:
		// CGNAT (Alibaba's metadata service answers at 100.100.100.200),
		// the IETF protocol-assignment block, the benchmarking range, the
		// reserved class E and deprecated IPv6 site-local.
		inSSRFCIDR(addr)
}

// nonRoutableCIDRs holds the address blocks IsPrivateAddr adds on top of
// the stdlib classifiers.
var nonRoutableCIDRs = mustParseCIDRs(
	"100.64.0.0/10", // CGNAT
	"192.0.0.0/24",  // IETF protocol assignments
	"198.18.0.0/15", // benchmarking
	"240.0.0.0/4",   // reserved (class E)
)

var nonRoutableCIDRs6 = mustParseCIDRs(
	"fec0::/10", // IPv6 site-local (deprecated)
)

func mustParseCIDRs(entries ...string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(entries))
	for _, e := range entries {
		_, netw, err := net.ParseCIDR(e)
		if err != nil {
			panic("httpguard: bad built-in CIDR " + e)
		}
		out = append(out, netw)
	}
	return out
}

func inSSRFCIDR(addr net.IP) bool {
	table := nonRoutableCIDRs
	if addr.To4() == nil {
		table = nonRoutableCIDRs6
	}
	for _, n := range table {
		if n.Contains(addr) {
			return true
		}
	}
	return false
}

// OptOut reports whether the operator explicitly allowed private
// provider endpoints (documented opt-out).
func OptOut() bool {
	return os.Getenv(OptOutEnv) == "1"
}

// lookupIPAddr resolves a hostname to its addresses. Package-level so
// tests can stub resolution — CI must not depend on live DNS, and the
// happy path (public redirect target) is otherwise untestable against
// httptest's loopback-only listeners.
var lookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return (&net.Resolver{}).LookupIPAddr(ctx, host)
}

// GuardLocation validates one redirect Location against the private-
// address policy: resolves the hostname and refuses when any resolved
// address is private.
func GuardLocation(ctx context.Context, loc *url.URL) error {
	if OptOut() {
		return nil
	}
	if loc == nil {
		return nil
	}
	host := loc.Hostname() // strip brackets and port; IPv6 literals too
	if host == "" {
		return &GuardError{Location: loc.String(), Reason: "missing host"}
	}
	addrs, err := lookupIPAddr(ctx, host)
	if err != nil {
		// An unresolvable redirect target is refused, not followed: the
		// write path (guardPublicURL) treats resolution failure the same
		// way, and following an unverifiable host would defeat the guard.
		return fmt.Errorf("httpguard: resolving redirect target %q: %w", host, err)
	}
	for _, addr := range addrs {
		if IsPrivateAddr(addr.IP) {
			return &GuardError{Location: loc.String(), Reason: privateReason(addr.IP)}
		}
	}
	return nil
}

// privateReason names the rejection class for operators.
func privateReason(addr net.IP) string {
	switch {
	case addr.IsLoopback():
		return "loopback"
	case addr.IsPrivate():
		return "RFC 1918"
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast():
		return "link-local"
	default:
		return "unspecified/non-routable"
	}
}

// defaultTimeout bounds a full non-streaming round trip (dial + headers +
// body). 30s matches the firecrawl emulation budget.
const defaultTimeout = 30 * time.Second

// newTransport is the tuned base for every guarded client.
//
// http.DefaultTransport's MaxIdleConnsPerHost is 2 — beyond two in-flight
// requests to one upstream, connections are not pooled at all, so a proxy
// running hundreds of concurrent requests to the same provider re-dials TLS for
// most of them. ResponseHeaderTimeout is the other half: without it an upstream
// that accepts a connection and then says nothing holds the goroutine (and,
// for a streaming client with no total timeout, holds it indefinitely).
//
// MaxConnsPerHost is deliberately left unset: a cap turns upstream slowness into
// queueing at our end, and the per-provider concurrency limits already bound the
// fan-out deliberately.
// defaultHeaderTimeout bounds the time to first response byte: after it,
// an upstream that accepted the connection and says nothing stops holding
// the goroutine. Shared as the default for NewClient/NewStreamingClient and
// overridable per caller — see ClientOption.
//
// This is NOT the firecrawl/ollamaweb total budget above. Chat providers use
// a streaming client with no total timeout, and claimed client web tools or
// an injected analyze_image force the complete (non-streaming) emulation
// detour: there the wall covers the whole model generation, not time to
// first byte. Thirty seconds routinely killed reasoning-model answers; five
// minutes matches the emulation loop's own total budget.
const defaultHeaderTimeout = 5 * time.Minute

// ClientOption tunes one guarded client without changing the shared
// tuning of the rest (pool sizing, dial/TLS budgets, SSRF redirect guard).
type ClientOption func(*transportTuning)

// transportTuning is the per-client override surface on top of the shared
// transport defaults. Zero fields mean "shared default".
type transportTuning struct {
	// headerTimeout overrides defaultHeaderTimeout when > 0.
	headerTimeout time.Duration
}

// WithHeaderTimeout sets the transport's ResponseHeaderTimeout: how long an
// upstream may take to produce response headers before the transport
// raises the header-wait failure. The five-minute default rescues a hung
// upstream while leaving a reasoning model's complete generation (the
// emulation detour is non-streaming) inside the wall; operators may lower it
// for a faster failure or raise it for a slower provider.
func WithHeaderTimeout(d time.Duration) ClientOption {
	return func(t *transportTuning) { t.headerTimeout = d }
}

// newTransport builds the tuned base. The option sees only the override
// surface; every field not overridden rides the shared defaults above.
func newTransport(opts ...ClientOption) *http.Transport {
	var tuned transportTuning
	for _, o := range opts {
		o(&tuned)
	}
	headerTimeout := defaultHeaderTimeout
	if tuned.headerTimeout > 0 {
		headerTimeout = tuned.headerTimeout
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 200
	t.MaxIdleConnsPerHost = 32
	t.IdleConnTimeout = 90 * time.Second
	t.TLSHandshakeTimeout = 10 * time.Second
	t.ResponseHeaderTimeout = headerTimeout
	t.ExpectContinueTimeout = 1 * time.Second
	t.DialContext = (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return t
}

// NewClient builds an http.Client whose redirect policy re-validates
// every redirect Location through the private-address guard. timeout is
// the TOTAL request budget (http.Client.Timeout covers dial + response
// headers + body read); pass 0 for the 30s default. Pass a negative
// timeout to build a streaming client (no total budget — long-lived
// streaming responses must not be cut off mid-body — while dial, TLS
// handshake, and response-header deadlines stay bounded through the
// tuned transport).
//
// Every client built here gets its OWN transport, so each caller has its own
// connection pool. Callers that should share a pool must share the client
// (see firecrawl's emulator client).
// followGuard is the CheckRedirect every guarded client uses: the default
// policy's 10-redirect cap PLUS the private-location re-validation. A
// custom CheckRedirect replaces Go's default policy wholesale — without
// the cap here a redirect loop would be followed indefinitely (the
// streaming client has no total timeout).
func followGuard(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("httpguard: stopped after 10 redirects")
	}
	return GuardLocation(req.Context(), req.URL)
}

func NewClient(timeout time.Duration, opts ...ClientOption) *http.Client {
	transport := newTransport(opts...)
	if timeout < 0 {
		// Streaming: no total budget, but every phase still bounded.
		return &http.Client{Transport: transport, CheckRedirect: followGuard}
	}
	if timeout == 0 {
		timeout = defaultTimeout
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: followGuard}
}

// NewStreamingClient builds an http.Client for long-lived streaming
// responses: no total body budget, but redirects are guarded and dial /
// TLS / response-header phases stay bounded through the shared default
// transport.
func NewStreamingClient(opts ...ClientOption) *http.Client {
	return NewClient(-1, opts...)
}
