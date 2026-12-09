// The capability-gap callback carries the fact the learning layer needs to
// decide: how many images the REQUEST carried. A 400 can name any chunk of
// the request — learning "this model cannot see" from a PDF-only rejection
// would blind a sighted model permanently.
package routing_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
)

// gapStubClassifies is a provider whose every attempt fails with a
// 400 naming images — the exact upstream wording the gap heuristic needs.
type gapStubClassifies struct{ id string }

func (s *gapStubClassifies) ID() string                          { return s.id }
func (s *gapStubClassifies) Capabilities() provider.Capabilities { return provider.Capabilities{} }

func (s *gapStubClassifies) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, &provider.UpstreamError{HTTPStatus: 400,
		Message: "This model does not support image input"}
}

func (s *gapStubClassifies) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, &provider.UpstreamError{HTTPStatus: 400,
		Message: "This model does not support image input"}
}

func (s *gapStubClassifies) RefreshCredentials(_ context.Context) error { return nil }

func gapExecutor(t *testing.T, count *int) *routing.Executor {
	t.Helper()
	reg := provider.NewLiveRegistry()
	reg.Register(&gapStubClassifies{id: "p1"})
	return routing.NewExecutor(routing.ExecutorConfig{
		Registry: reg,
		Health:   routing.NewHealthTracker(),
		OnCapabilityGap: func(entry routing.ChainEntry, images int) {
			*count = images
		},
	})
}

func TestExecutor_OnCapabilityGapCarriesTheRequestImages(t *testing.T) {
	// An image-bearing request that hits a vision gap: the callback sees 1.
	var count int
	ex := gapExecutor(t, &count)
	req := ir.Request{Model: "m", Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{
		ir.ImagePart{Source: "base64", MediaType: "image/png", Data: "AAAA"},
	}}}}
	_, _, err := ex.Execute(t.Context(), []routing.ChainEntry{{ProviderID: "p1", Model: "m"}}, req)
	if err != nil {
		t.Log("execute error (expected: provider cannot serve):", err)
	}
	if count != 1 {
		t.Fatalf("image-bearing request: callback saw %d images, want 1", count)
	}
}

func TestExecutor_OnCapabilityGapWithoutImages(t *testing.T) {
	var count int
	ex := gapExecutor(t, &count)
	req := ir.Request{Model: "m", Messages: []ir.Message{{Role: ir.RoleUser,
		Parts: []ir.Part{ir.ToolCallPart{ID: "t1", Name: "Read", Input: json.RawMessage(`{}`)}}}}}
	_, _, err := ex.Execute(t.Context(), []routing.ChainEntry{{ProviderID: "p1", Model: "m"}}, req)
	if err != nil {
		t.Log("execute error (expected: provider cannot serve):", err)
	}
	if count != 0 {
		t.Fatalf("document-only request: callback saw %d images, want 0", count)
	}
}
