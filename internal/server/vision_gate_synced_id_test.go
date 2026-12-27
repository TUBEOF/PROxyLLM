// The learned-vision gate runs on the ROUTING id (the chain entry's model,
// which for synced rows is "type/name") — the model row stores the bare
// wire name. The lookup resolves BOTH forms, or the gate silently misses
// every synced row and the blind provider stays in the chain, gets the
// image request dispatched, fails, and the request falls over.
package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/translate/ir"

	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
)

type blindStub struct{ id string }

func (s *blindStub) ID() string { return s.id }
func (s *blindStub) Capabilities() provider.Capabilities {
	return provider.Capabilities{Streaming: true}
}
func (s *blindStub) Type() string { return "ollama-cloud" }
func (s *blindStub) Complete(_ context.Context, _ ir.Request) (ir.Response, error) {
	return ir.Response{}, nil
}
func (s *blindStub) Stream(_ context.Context, _ ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, nil
}
func (s *blindStub) RefreshCredentials(_ context.Context) error { return nil }

func TestRouter_LearnedVisionGateSeesSyncedRows(t *testing.T) {
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	for _, id := range []string{"blind", "seeing"} {
		if err := st.EnsureProvider(ctx, id, "custom-openai", id); err != nil {
			t.Fatal(err)
		}
	}
	// Synced-style row: id "ollama-cloud/chat-model", name "chat-model".
	if err := st.PutModel(ctx, storage.Model{
		ID: "ollama-cloud/chat-model", ProviderID: "blind", Name: "chat-model",
		Capabilities: json.RawMessage(`{"vision":false}`)}); err != nil {
		t.Fatal(err)
	}

	reg := provider.NewLiveRegistry()
	reg.Register(&blindStub{id: "blind"})
	reg.Register(&blindStub{id: "seeing"})
	r := routing.NewRouter(routing.Config{
		Rules: []routing.Rule{{MatchModel: "ollama-cloud/chat-model",
			Chain: []string{"blind", "seeing"}, Priority: 100, Enabled: true}},
	}, routing.WithRegistry(reg), routing.WithModelVisionLookup(modelVisionLookup(st)))

	_, trace, err := r.ResolveChainFor("ollama-cloud/chat-model",
		provider.Capabilities{Vision: true},
		routing.WithRequestContext(ctx))
	if err != nil {
		t.Fatalf("ResolveChainFor: %v", err)
	}
	for _, ev := range trace.Events() {
		if ev.Type == routing.EventSkipped && ev.ProviderID == "blind" {
			return // the learned fact gated the blind entry off the chain
		}
	}
	t.Fatalf("the blind synced model was not skipped: %+v", trace.Events())
}
