package routing_test

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/provider/ollamacloud"
	"github.com/tubeof/proxyllm/internal/provider/ollamanative"
	"github.com/tubeof/proxyllm/internal/routing"
)

// Error-classification contract tests, RED-GREEN. The table derives from
// the upstream error surfaces (status + structured body code) — never from
// implementation behavior:
//
//	The structured body error.code is a tier ABOVE the HTTP-status tier:
//	  rate_limit_exceeded          → backoff + failover
//	  server_error                 → backoff + failover
//	  content_filter /
//	  content_policy_violation     → NEVER fail over (compliance risk)
//	  insufficient_quota           → fail over immediately
//	  400/401/403/404/422          → never retry
//	Early-stream failures (before first content byte: 408/429/5xx/TLS
//	reset) are safe to retry/fail over; mid-stream failures must NOT be
//	retried or provider-swapped.
//	Streaming requests are never retried once dispatched.

// upstreamErr builds a typed provider error the way providers return them
// from Complete (both classification tiers present).
func upstreamErr(status int, bodyCode, msg string) error {
	return &provider.UpstreamError{HTTPStatus: status, Code: bodyCode, Message: msg}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		position routing.FailurePosition
		wantCls  routing.Class
		wantAct  routing.RetryAction
	}{
		// --- transport tier: no HTTP response at all ---
		{"transport pre-stream retries same provider", errors.New("connection refused"), routing.PreStream,
			routing.ClassTransport, routing.ActionRetrySame},
		{"TLS reset pre-stream retries same provider", errors.New("tls handshake reset"), routing.PreStream,
			routing.ClassTransport, routing.ActionRetrySame},
		{"timeout pre-stream retries same provider", errors.New("i/o timeout"), routing.PreStream,
			routing.ClassTransport, routing.ActionRetrySame},
		{"typed error with no status is transport", &provider.UpstreamError{Message: "no response"}, routing.PreStream,
			routing.ClassTransport, routing.ActionRetrySame},

		// --- tier 2: body error.code wins over the HTTP status ---
		{"429 + rate_limit_exceeded retries same provider with backoff", upstreamErr(429, "rate_limit_exceeded", "slow down"), routing.PreStream,
			routing.ClassRateLimit, routing.ActionRetrySame},
		{"529 + server_error retries same provider first", upstreamErr(529, "server_error", "overloaded"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"content_filter never fails over", upstreamErr(400, "content_filter", "policy"), routing.PreStream,
			routing.ClassContentFilter, routing.ActionTerminal},
		{"content_policy_violation never fails over", upstreamErr(400, "content_policy_violation", "policy"), routing.PreStream,
			routing.ClassContentFilter, routing.ActionTerminal},
		{"insufficient_quota fails over immediately", upstreamErr(402, "insufficient_quota", "billing"), routing.PreStream,
			routing.ClassInsufficientQuota, routing.ActionFailOver},
		{"429 + insufficient_quota: body tier wins → failover, not retry", upstreamErr(429, "insufficient_quota", "billing"), routing.PreStream,
			routing.ClassInsufficientQuota, routing.ActionFailOver},

		// --- tier 1: HTTP status when the body carries no known code ---
		{"429 without body code retries same", upstreamErr(429, "", "slow down"), routing.PreStream,
			routing.ClassRateLimit, routing.ActionRetrySame},
		{"408 retries same provider first", upstreamErr(408, "", "timeout"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"500 retries same provider first", upstreamErr(500, "", "boom"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"503 retries same provider first", upstreamErr(503, "", "unavailable"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"529 (Anthropic overload) retries same provider first", upstreamErr(529, "", "overloaded"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"400 never retries", upstreamErr(400, "", "bad request"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},
		{"401 never retries", upstreamErr(401, "", "unauthorized"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},
		{"403 never retries", upstreamErr(403, "", "forbidden"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},
		{"404 never retries", upstreamErr(404, "", "unknown model"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},
		{"422 never retries", upstreamErr(422, "", "invalid"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},

		// --- unknown body code falls through to the status tier ---
		{"unknown body code on 500 retries same via status tier", upstreamErr(500, "weird_new_code", "boom"), routing.PreStream,
			routing.ClassServerError, routing.ActionRetrySame},
		{"unknown body code on 400 stays terminal via status tier", upstreamErr(400, "weird_new_code", "bad"), routing.PreStream,
			routing.ClassClientError, routing.ActionTerminal},

		// --- mid-stream is ALWAYS terminal, regardless of class ---
		{"mid-stream 429 is terminal (position outranks class)", upstreamErr(429, "rate_limit_exceeded", "slow down"), routing.MidStream,
			routing.ClassRateLimit, routing.ActionTerminal},
		{"mid-stream 500 is terminal", upstreamErr(500, "", "boom"), routing.MidStream,
			routing.ClassServerError, routing.ActionTerminal},
		{"mid-stream transport is terminal", errors.New("connection reset mid answer"), routing.MidStream,
			routing.ClassTransport, routing.ActionTerminal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := routing.ClassifyError(tc.err, tc.position)
			if got.Class != tc.wantCls || got.Action != tc.wantAct {
				t.Errorf("ClassifyError(%v, %s) = class %s action %s, want class %s action %s",
					tc.err, tc.position, got.Class, got.Action, tc.wantCls, tc.wantAct)
			}
			if got.FailurePosition != tc.position {
				t.Errorf("FailurePosition = %s, want %s (the trace must record it)",
					got.FailurePosition, tc.position)
			}
		})
	}
}

// TestClassify_ServerErrorRetriesSameProviderFirst: a server status is a load
// signal like a rate limit — the same provider gets the retry first, and the
// chain moves on only after the retry budget is spent.
func TestClassify_ServerErrorRetriesSameProviderFirst(t *testing.T) {
	for _, status := range []int{408, 500, 503, 529} {
		got := routing.ClassifyError(upstreamErr(status, "", "overloaded"), routing.PreStream)
		if got.Class != routing.ClassServerError || got.Action != routing.ActionRetrySame {
			t.Errorf("status %d = class %s action %s, want server_error/retry_same", status, got.Class, got.Action)
		}
	}
}

// TestClassify_ConnectionErrorRetriesSameProviderFirst: a connection that was
// open and broke, a typed upstream error without a response, a timeout and a
// refused or unreachable dial are all worth one more attempt against the same
// host — the load or the path may have cleared.
func TestClassify_ConnectionErrorRetriesSameProviderFirst(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want routing.Class
	}{
		{"typed upstream error without a status", &provider.UpstreamError{Message: "no response"}, routing.ClassTransport},
		{"generic error after the connection opened", errors.New("connection reset by peer"), routing.ClassTransport},
		{"response header timeout", headerTimeoutErr{}, routing.ClassTransport},
		{"dial refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, routing.ClassNetwork},
		{"network unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH}, routing.ClassNetwork},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := routing.ClassifyError(tc.err, routing.PreStream)
			if got.Class != tc.want || got.Action != routing.ActionRetrySame {
				t.Errorf("class %s action %s, want %s/retry_same", got.Class, got.Action, tc.want)
			}
		})
	}
}

// TestClassify_InvalidCertificateFailsOverWithoutRetry: a certificate the
// client will not accept and a hostname that does not resolve cannot succeed
// on a second attempt — the class still names the network failure, but the
// chain moves on at once. A refused or unreachable dial is the contrast case:
// the same class, but the path may return within the retry budget, so it
// retries the same provider first.
func TestClassify_InvalidCertificateFailsOverWithoutRetry(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"unknown certificate authority", x509.UnknownAuthorityError{}},
		{"certificate hostname mismatch", x509.HostnameError{Host: "wrong.example"}},
		{"invalid certificate", x509.CertificateInvalidError{Reason: x509.Expired}},
		{"unresolvable hostname", &net.DNSError{Err: "no such host", Name: "wrong.example"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := routing.ClassifyError(tc.err, routing.PreStream)
			if got.Class != routing.ClassNetwork || got.Action != routing.ActionFailOver {
				t.Errorf("class %s action %s, want network/failover", got.Class, got.Action)
			}
		})
	}

	// The permanent failures above must not swallow the retryable dials with
	// them: a refused connection failed over identically before the
	// network/transport split grew the permanent-vs-retryable distinction, so
	// this case is what separates the two readings of the class.
	got := routing.ClassifyError(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, routing.PreStream)
	if got.Class != routing.ClassNetwork || got.Action != routing.ActionRetrySame {
		t.Errorf("refused dial = class %s action %s, want network/retry_same (only the permanent connect failures fail over at once)", got.Class, got.Action)
	}
}

// Wrapped upstream errors must classify identically — providers wrap typed
// errors with request context (fmt.Errorf %w), and classification must not
// be defeated by wrapping.
func TestClassifyError_WrappedUpstreamError(t *testing.T) {
	inner := upstreamErr(429, "rate_limit_exceeded", "slow down")
	wrapped := fmt.Errorf("provider ollama: chat attempt: %w", inner)

	got := routing.ClassifyError(wrapped, routing.PreStream)
	if got.Class != routing.ClassRateLimit || got.Action != routing.ActionRetrySame {
		t.Errorf("wrapped classification = class %s action %s, want rate_limit/retry_same", got.Class, got.Action)
	}
}

// Ollama Cloud answers an exhausted usage window with the same 429 status a
// full request queue uses; the body wording is the only separation. The
// exhaustion wording is the upstream's own ("you have reached your session
// usage limit, upgrade for higher limits"), so only the ollama-cloud
// provider turns it into the quota class.
func TestClassify_OllamaCloudUsageLimitIsQuotaExhausted(t *testing.T) {
	p := ollamacloud.New("acc", "https://ollama.example", "key", provider.Capabilities{})
	c := routing.ClassifyErrorFor(p,
		upstreamErr(429, "", "you have reached your session usage limit, upgrade for higher limits"),
		routing.PreStream)
	if c.Class != routing.ClassInsufficientQuota || c.Action != routing.ActionFailOver {
		t.Errorf("class = %s/%s, want insufficient_quota/failover", c.Class, c.Action)
	}
}

// A full request queue stays a rate limit, and the usage-limit wording is
// not a shared classification rule: the same body on another provider type
// stays a rate limit too.
func TestClassify_OllamaCloudConcurrentRequestsIsRateLimit(t *testing.T) {
	cloud := ollamacloud.New("acc", "https://ollama.example", "key", provider.Capabilities{})
	c := routing.ClassifyErrorFor(cloud,
		upstreamErr(429, "", "too many concurrent requests"), routing.PreStream)
	if c.Class != routing.ClassRateLimit || c.Action != routing.ActionRetrySame {
		t.Errorf("concurrent-request 429 = %s/%s, want rate_limit/retry_same", c.Class, c.Action)
	}

	native := ollamanative.New("local", "http://127.0.0.1:11434", "", provider.Capabilities{})
	c = routing.ClassifyErrorFor(native,
		upstreamErr(429, "", "you have reached your session usage limit, upgrade for higher limits"),
		routing.PreStream)
	if c.Class != routing.ClassRateLimit || c.Action != routing.ActionRetrySame {
		t.Errorf("usage-limit wording on ollama-native = %s/%s, want rate_limit/retry_same", c.Class, c.Action)
	}
}

// AsUpstreamError extracts both tiers for route_trace (error_code + HTTP
// status recorded per attempt).
func TestAsUpstreamError(t *testing.T) {
	if _, _, ok := routing.AsUpstreamError(errors.New("plain")); ok {
		t.Error("plain error must not extract as upstream")
	}
	status, code, ok := routing.AsUpstreamError(upstreamErr(503, "server_error", "down"))
	if !ok || status != 503 || code != "server_error" {
		t.Errorf("AsUpstreamError = (%d, %q, %v), want (503, server_error, true)", status, code, ok)
	}
}
