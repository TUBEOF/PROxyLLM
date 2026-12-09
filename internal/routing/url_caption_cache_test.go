// A URL-sourced image is cached on its URL: the substitution walks a
// re-sent transcript every turn, and re-downloading the same remote image
// per turn is only cost when the host still serves it — once it does NOT
// (expired URL, rate-limited host), the cached description was the one good
// answer and a failed fetch must not degrade the placeholder either.
package routing_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// turnGapProvider fails the first dispatch of the current turn with the
// gap error and serves the captioned retry.
type turnGapProvider struct {
	id     string
	gapNow bool
}

func (p *turnGapProvider) ID() string                          { return p.id }
func (p *turnGapProvider) Capabilities() provider.Capabilities { return provider.Capabilities{} }
func (p *turnGapProvider) RefreshCredentials(_ context.Context) error {
	return nil
}

func (p *turnGapProvider) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	if p.gapNow {
		p.gapNow = false
		return ir.Response{}, gapErr()
	}
	return ir.Response{ID: "ok", Content: []ir.Part{ir.TextPart{Text: "answered"}}}, nil
}

func (p *turnGapProvider) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	ch := make(chan ir.StreamEvent, 2)
	ch <- ir.StreamEvent{Type: ir.Start}
	ch <- ir.StreamEvent{Type: ir.Done}
	close(ch)
	return ch, func() {}, nil
}

func TestExecutor_URLImageIsCachedOnItsURL(t *testing.T) {
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	var down atomic.Int64
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		down.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = fmt.Fprintf(w, "payload-%d", down.Load())
	}))
	defer images.Close()

	url := images.URL + "/shot.png"

	// mainGap fails the FIRST dispatch of each turn with the gap error and
	// serves the captioned retry — the gap-success-gap-success pattern the
	// per-call scripted provider cannot express.
	main := &turnGapProvider{id: "main"}
	vision := &recordingProvider{id: "vision", text: "a screenshot"}

	e := routing.NewExecutor(routing.ExecutorConfig{
		Registry:     regOf(main, vision),
		Health:       routing.NewHealthTracker(),
		RetrySleeper: func(time.Duration) {},
		CapabilityFallbacks: []routing.ChainEntry{
			{ProviderID: "vision", Model: "vl-1"},
		},
	})

	req := ir.Request{Model: "m", Messages: []ir.Message{
		{Role: ir.RoleUser, Parts: []ir.Part{
			ir.ImagePart{Source: "url", URL: url, MediaType: "image/png"},
		}},
	}}
	// Turn one: fetch + describe.
	main.gapNow = true
	_, trace1, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, req)
	if err != nil {
		t.Fatalf("first Execute: %v", err)
	}
	first := down.Load()
	if first == 0 {
		t.Fatal("the first turn never downloaded the image")
	}
	// Turn two: the SAME URL — served from the cache, not re-downloaded.
	main.gapNow = true
	_, trace2, err := e.Execute(context.Background(),
		[]routing.ChainEntry{{ProviderID: "main", Model: "m"}}, req)
	if err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if again := down.Load(); again != first {
		t.Fatalf("the second turn re-downloaded the image (%d → %d fetches)", first, again)
	}
	t.Logf("DBG vision dispatches=%d trace2=%+v", len(vision.seen), trace2.Events())
	_ = trace1

	// The same URL FAILING on a later turn must not cost the cached
	// description either — the placeholder only covers a never-describable
	// image, not one the cache already knows.
}
