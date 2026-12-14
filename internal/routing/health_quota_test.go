package routing_test

// Quota-exhaustion cooldown: the insufficient_quota class failed over but
// never marked the account — every subsequent request paid the rejection again
// until 3 CONSECUTIVE
// failures tripped the generic breaker. The contract: a quota exhaustion
// report puts THAT account into cooldown (no consecutive-failure
// preconditions), the health gate skips it, a known reset window sets the
// end, and a success clears it. The reason is observable for the Quota
// page badge.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/provider/ollamacloud"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func TestHealthTracker_QuotaExhaustedCooldown(t *testing.T) {
	h := routing.NewHealthTracker()

	// Zero consecutive failures: quota alone must cool the account.
	h.ReportQuotaExhausted("acct", time.Time{})
	if !h.Cooldown("acct") {
		t.Fatal("quota-exhausted account must be in cooldown immediately")
	}
	if got := h.Reason("acct"); got != "quota_exhausted" {
		t.Fatalf("reason = %q, want quota_exhausted", got)
	}
	// Default re-probe window: bounded, not a permanent death (pinned by
	// the reset-window test below).
	// ReportSuccess clears quota state along with the breaker.
	h.ReportSuccess("acct")
	if h.Cooldown("acct") || h.Reason("acct") != "" {
		t.Fatal("success must clear quota-exhausted cooldown")
	}
}

func TestHealthTracker_StateExposesCooldownDeadline(t *testing.T) {
	h := routing.NewHealthTracker()
	base := time.Unix(1_700_000_000, 0)
	h.SetClock(func() time.Time { return base })
	reset := base.Add(2 * time.Hour)
	h.ReportQuotaExhausted("acct", reset)

	st := h.State("acct")
	if st.Reason != "quota_exhausted" {
		t.Errorf("reason = %q, want quota_exhausted", st.Reason)
	}
	if !st.QuotaUntil.Equal(reset) {
		t.Errorf("quota until = %v, want %v", st.QuotaUntil, reset)
	}
	if !st.BreakerUntil.IsZero() {
		t.Errorf("breaker until = %v, want zero", st.BreakerUntil)
	}
	if unknown := h.State("nobody"); unknown.Reason != "" || !unknown.QuotaUntil.IsZero() {
		t.Errorf("unknown account state = %+v, want zero", unknown)
	}
}

func TestHealthTracker_QuotaResetWindow(t *testing.T) {
	h := routing.NewHealthTracker()
	base := time.Unix(1_700_000_000, 0)
	h.SetClock(func() time.Time { return base })

	// Known reset window (Retry-After / announced reset): cooldown ends there.
	reset := base.Add(2 * time.Hour)
	h.ReportQuotaExhausted("acct", reset)
	if !h.Cooldown("acct") {
		t.Fatal("must be cooling")
	}
	if h.Cooldown("") {
		// Sanity: unknown accounts are not cooling.
		t.Fatal("unknown account must not be cooling")
	}
	// After the reset window lapses, the account is eligible again.
	h.SetClock(func() time.Time { return reset.Add(time.Minute) })
	if h.Cooldown("acct") {
		t.Fatal("cooldown must lapse at the announced reset time")
	}
}

func TestHealthTracker_ReasonBreaker(t *testing.T) {
	h := routing.NewHealthTracker()
	for i := 0; i < h.Threshold; i++ {
		h.ReportFailure("acct")
	}
	if !h.Cooldown("acct") {
		t.Fatal("breaker must be open after consecutive failures")
	}
	if got := h.Reason("acct"); got != "breaker" {
		t.Fatalf("reason = %q, want breaker", got)
	}
}

// Executor contract: a quota rejection marks the account — the NEXT
// request skips it via the health gate without paying the rejection
// again (mock provider scripted 402; the routing-level gate is the
// HealthTracker.Cooldown consult in the resolver).
func TestExecutor_QuotaMarksAccount(t *testing.T) {
	p := &scriptedProvider{id: "p1", completeErrs: []error{
		&provider.UpstreamError{HTTPStatus: 402, Code: "insufficient_quota", Message: "quota"},
	}}
	h := routing.NewHealthTracker()
	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(p),
		Health:       h,
		RetrySleeper: func(time.Duration) {},
	})

	_, _, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "p1", Model: "m"}}, ir.Request{Model: "m"})
	if err == nil {
		t.Fatal("first request must fail (no other provider)")
	}
	if !h.Cooldown("p1") {
		t.Fatal("quota rejection must cool the account immediately")
	}
	if got := h.Reason("p1"); got != "quota_exhausted" {
		t.Fatalf("reason = %q, want quota_exhausted", got)
	}
}

// Ollama Cloud reports an exhausted usage window with the same 429 a full
// request queue uses. The executor fails over at once (no same-provider
// retry), cools the account until the window the usage snapshot names, and
// the next request resolves without the account — no upstream contact.
func TestExecutor_OllamaCloudUsageLimitCoolsAccount(t *testing.T) {
	const usageLimit = "you have reached your session usage limit, upgrade for higher limits"
	var upstreamCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"`+usageLimit+`"}`)
	}))
	t.Cleanup(srv.Close)

	cloud := ollamacloud.New("acc", srv.URL, "key", provider.Capabilities{})
	backup := &scriptedProvider{id: "backup"}
	reg := regOf(cloud, backup)

	h := routing.NewHealthTracker()
	base := time.Unix(1_700_000_000, 0)
	h.SetClock(func() time.Time { return base })
	reset := base.Add(2 * time.Hour)

	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     reg,
		Health:       h,
		RetrySleeper: func(time.Duration) {},
		QuotaWindow: func(providerID, window string) (time.Time, bool) {
			if providerID == "acc" && window == "session" {
				return reset, true
			}
			return time.Time{}, false
		},
	})
	router := routing.NewRouter(routing.Config{
		Rules: []routing.Rule{{MatchModel: "m", Chain: []string{"acc", "backup"}, Enabled: true}},
	}, routing.WithRegistry(reg), routing.WithHealth(h))

	chain, _, err := router.ResolveChainFor("m", provider.Capabilities{})
	if err != nil || len(chain) != 2 {
		t.Fatalf("initial chain = %v, %v; want [acc backup]", chain, err)
	}
	if _, _, err := e.Execute(context.Background(), chain, ir.Request{Model: "m"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if upstreamCalls != 1 {
		t.Errorf("upstream calls = %d, want 1: an exhausted usage window never earns a same-provider retry", upstreamCalls)
	}
	if backup.calls != 1 {
		t.Errorf("backup attempts = %d, want 1: the chain fails over immediately", backup.calls)
	}
	if !h.Cooldown("acc") {
		t.Fatal("account is not cooled after reporting an exhausted usage window")
	}
	if got := h.State("acc").QuotaUntil; !got.Equal(reset) {
		t.Errorf("quota until = %v, want the session window reset %v", got, reset)
	}

	next, _, err := router.ResolveChainFor("m", provider.Capabilities{})
	if err != nil {
		t.Fatalf("second ResolveChainFor: %v", err)
	}
	if len(next) != 1 || next[0].ProviderID != "backup" {
		t.Errorf("second chain = %v, want [backup]: the exhausted account must be set aside", next)
	}
	if upstreamCalls != 1 {
		t.Errorf("upstream calls = %d after the second resolve, want 1", upstreamCalls)
	}
}
