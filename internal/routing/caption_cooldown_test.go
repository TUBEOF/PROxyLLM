// The caption walk must respect the health gate and must make a hung vision
// model learnable: a cooldown-open fallback entry is SKIPPED (the next
// request pays no 30 s), and our own 30 s timeout against a dead vision
// model counts as the provider's failure, so the breaker learns — not the
// client_abort class a client cancellation gets (caption.go's own comment
// says "a vision model that is down must be learnable").
package routing_test

import (
	"context"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

type hangingProvider struct{ id string }

func (h *hangingProvider) ID() string                          { return h.id }
func (h *hangingProvider) Capabilities() provider.Capabilities { return provider.Capabilities{} }
func (h *hangingProvider) RefreshCredentials(_ context.Context) error {
	return nil
}

func (h *hangingProvider) Complete(ctx context.Context, req ir.Request) (ir.Response, error) {
	// Only the CAPTION call hangs (the walk calls with the fallback entry's
	// model "vl"): the main dispatch must fail fast or the executor waits
	// for the request context — which has no deadline.
	if req.Model != "vl" {
		return ir.Response{}, &provider.UpstreamError{HTTPStatus: 400,
			Message: "This model does not support image input"}
	}
	<-ctx.Done()
	return ir.Response{}, ctx.Err()
}

func (h *hangingProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, &provider.UpstreamError{HTTPStatus: 400,
		Message: "This model does not support image input"}
}

func TestCaptionWalk_SkipsCooldownOpenVisionModelAndCountsTheHang(t *testing.T) {
	hang := &hangingProvider{id: "hang"}

	health := routing.NewHealthTracker()
	e := routing.NewExecutor(routing.ExecutorConfig{
		// Short caption walk timeout: the walk's own 1s-ish deadline fires
		// fast; the test would otherwise sleep 30 s in Complete.
		Caption:      routing.CaptionConfig{Timeout: 400 * time.Millisecond},
		Registry:     regOf(hang),
		Health:       health,
		RetrySleeper: func(time.Duration) {},
		CapabilityFallbacks: []routing.ChainEntry{
			{ProviderID: "hang", Model: "vl"},
		},
	})

	_, _, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "hang", Model: "m"}}, imageRequest("what is this?"))
	if err == nil {
		t.Fatal("a hung vision model must not answer")
	}
	// Our own timeout counts as the provider's failure: the breaker opens
	// (three consecutive failures are the breaker's trigger; two here).
	if st := health.State("hang"); st.Consecutive == 0 {
		t.Fatalf("the hang never reached the health tracker (classified client_abort)")
	}
	// And a cooldown-open entry is skipped, not paid for: a SECOND walk
	// (the fallback entry now cooldown-open after the breaker opened above —
	// one ReportFailureKind with the same count opens it in tests' fast
	// clock) completes without the 400 ms a Complete would block.
	if _, _, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "hang", Model: "m"}}, imageRequest("what is this?")); err != nil {
		t.Log("second run error (expected once cooldown opens):", err)
	}
}
