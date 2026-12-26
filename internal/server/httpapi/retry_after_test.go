package httpapi

// A request that ends because an upstream announced a wait must carry that
// wait to the client. The Anthropic rate-limit reference documents the
// retry-after header on 429 (Messages API 2023-06-01, accessed 2026-12-14) and
// the OpenAI error reference documents Retry-After on 429 (accessed
// 2026-12-14), so both surfaces forward the announced seconds. The Ollama
// error reference documents only the {"error":"…"} body and no wait (accessed
// 2026-12-14), so that surface carries the documented body and no invented
// header.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
)

// announcedRateLimitChain returns the production terminal error of a
// one-provider chain that was rate-limited with the given announced wait: an
// exhausted chain wrapping the last UpstreamError.
func announcedRateLimitChain(t *testing.T, wait time.Duration) error {
	t.Helper()
	return chainError(t, []routing.ChainEntry{{ProviderID: "p1", Model: "m"}},
		mapProvider{id: "p1", err: &provider.UpstreamError{
			HTTPStatus: http.StatusTooManyRequests,
			Type:       "rate_limit_exceeded",
			RetryAfter: wait,
			Message:    "slow down",
		}})
}

func TestWriteRouteError_AnnouncedWaitReachesTheSurface(t *testing.T) {
	// 12.4s is past the executor's 3s backoff ceiling (the announced-wait
	// path) and must round up to 13 — the reported wait, not the ceiling.
	err := announcedRateLimitChain(t, 12400*time.Millisecond)

	cases := []struct {
		name          string
		ew            errorWriter
		wantHeader    string
		wantErrorBody bool
	}{
		{"anthropic messages", anthropicErrorWriter(), "13", false},
		{"openai chat and responses", openAIErrorWriter(), "13", false},
		{"ollama chat", ollamaErrorWriter(), "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			status, _ := (&api{}).writeRouteError(rec, tc.ew, err)
			if status != http.StatusTooManyRequests || rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d / recorder %d, want 429", status, rec.Code)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantHeader {
				t.Errorf("Retry-After = %q, want %q", got, tc.wantHeader)
			}
			if tc.wantErrorBody {
				var body struct {
					Error string `json:"error"`
				}
				if jsonErr := json.Unmarshal(rec.Body.Bytes(), &body); jsonErr != nil || body.Error == "" {
					t.Errorf("body = %q, want the documented {\"error\":\"…\"} shape (%v)",
						rec.Body.String(), jsonErr)
				}
			}
		})
	}
}

// A rate limit that announced no wait must not invent one.
func TestWriteRouteError_NoAnnouncedWaitSetsNoRetryAfter(t *testing.T) {
	err := announcedRateLimitChain(t, 0)

	for _, tc := range []struct {
		name string
		ew   errorWriter
	}{
		{"anthropic messages", anthropicErrorWriter()},
		{"openai chat and responses", openAIErrorWriter()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if status, _ := (&api{}).writeRouteError(rec, tc.ew, err); status != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429", status)
			}
			if got := rec.Header().Get("Retry-After"); got != "" {
				t.Errorf("Retry-After = %q, want unset without an announced wait", got)
			}
		})
	}
}
