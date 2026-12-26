package modelsync

// Tag contract tests (ADR-010 extension, model identity): a synced row's ID
// is "<tag>/<upstream-name>" — a fixed provider type imports under its
// catalog tag, a custom provider under the tag stored in its own row, and the
// Name column carries the bare upstream wire name. The tag is part of the
// identity, so renaming it re-imports the models under the new ID.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
)

func TestSync_PrefixesImportedModelIDs(t *testing.T) {
	// A custom provider's own tag is its model identity.
	ctx := context.Background()
	s := openStore(t, "acc-a")
	if err := s.PutProvider(ctx, storage.Provider{
		ID: "acc-a", Type: "custom-openai", Name: "acc-a",
		Config: json.RawMessage(`{"base_url":"https://alpha.example/v1","tag":"myhost"}`),
	}); err != nil {
		t.Fatalf("PutProvider: %v", err)
	}
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{
		{Name: "glm-5.3"}, {Name: "llama-4"},
	}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The ID carries the row tag; the Name is the bare wire name.
	m := mustGet(t, s, "myhost/glm-5.3")
	if m.ProviderID != "acc-a" || m.Name != "glm-5.3" || m.Origin != storage.ModelSyncedOrigin {
		t.Errorf("imported model mismatch: %+v", m)
	}
	if _, err := s.GetModel(ctx, "llama-4"); err == nil {
		t.Error("an id without the model-identity tag must not exist")
	}
	if _, err := s.GetModel(ctx, "myhost/llama-4"); err != nil {
		t.Errorf("myhost/llama-4: %v", err)
	}
}

func TestSync_DefaultPrefixIsProviderType(t *testing.T) {
	// A fixed type imports under its catalog tag; a custom provider imports
	// under the tag its row carries (the fixtures below carry the type's
	// import tag).
	s := openStore(t, "acc-a", "acc-b")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", typ: "anthropic",
		list: []provider.ModelInfo{{Name: "model-x"}}}).asLister())
	reg.Register((&stubProvider{id: "acc-b",
		list: []provider.ModelInfo{{Name: "model-y"}}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if _, err := s.GetModel(context.Background(), "anthropic/model-x"); err != nil {
		t.Fatalf("fixed type tag missing: %v", err)
	}
	if m := mustGet(t, s, "anthropic/model-x"); m.Name != "model-x" {
		t.Errorf("wire name = %q, want model-x", m.Name)
	}
	if m := mustGet(t, s, "custom-openai/model-y"); m.Name != "model-y" {
		t.Errorf("custom provider wire name = %q, want model-y", m.Name)
	}
}

func TestSync_TagChangeReimportsUnderNewID(t *testing.T) {
	// The tag is part of the identity: changing a custom provider's row tag
	// means the old tagged row is upstream-dropped (synced origin) and the
	// model re-imports under the new ID. Operator rows survive as always.
	ctx := context.Background()
	s := openStore(t, "acc-a")
	putTag := func(tag string) {
		t.Helper()
		if err := s.PutProvider(ctx, storage.Provider{
			ID: "acc-a", Type: "custom-openai", Name: "acc-a",
			Config: json.RawMessage(`{"base_url":"https://alpha.example/v1","tag":"` + tag + `"}`),
		}); err != nil {
			t.Fatalf("PutProvider %s: %v", tag, err)
		}
	}
	putTag("original")
	reg := &fakeRegistry{}
	reg.Register((&stubProvider{id: "acc-a", list: []provider.ModelInfo{{Name: "model-x"}}}).asLister())

	if _, err := New(s, reg, testLogger()).Run(ctx); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if _, err := s.GetModel(ctx, "original/model-x"); err != nil {
		t.Fatalf("first sync missing tagged row: %v", err)
	}

	putTag("renamed")
	if _, err := New(s, reg, testLogger()).Run(ctx); err != nil {
		t.Fatalf("Run 2: %v", err)
	}

	if _, err := s.GetModel(ctx, "renamed/model-x"); err != nil {
		t.Fatalf("re-sync under the new tag missing: %v", err)
	}
	if _, err := s.GetModel(ctx, "original/model-x"); !isNotFound(err) {
		t.Errorf("old tagged synced row must be dropped, got %v", err)
	}
}
