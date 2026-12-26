package webui

// The SPA does not send `compat` on model saves
// (the knobs are internal) — a plain UPSERT would then wipe the
// stored blob on EVERY operator save. The contract: an absent compat
// field PRESERVES the stored blob (the sync's detected context window); an
// EXPLICIT compat field still replaces it (the field stays the wire
// contract, and null/cleared blobs remain expressible for API users).

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

func TestModels_PutWithoutCompatPreservesBlob(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()
	if err := e.st.EnsureProvider(ctx, "prov-a", "ollama-cloud", "A"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := e.st.PutModel(ctx, storage.Model{
		ID:         "ollamacloud/m",
		ProviderID: "prov-a",
		Name:       "m",
		Compat:     json.RawMessage(`{"context_window":131072}`),
	}); err != nil {
		t.Fatalf("seed model: %v", err)
	}

	// The SPA save: NO compat field at all.
	w := e.authedCall(t, http.MethodPut, "/api/admin/models/ollamacloud/m",
		`{"provider_id":"prov-a","name":"m","capabilities":{"vision":true},"priority":5}`, s)
	assertStatus(t, w, http.StatusOK, "put model without compat")

	row, err := e.st.GetModel(ctx, "ollamacloud/m")
	if err != nil {
		t.Fatalf("get model: %v", err)
	}
	var compat map[string]any
	if err := json.Unmarshal(row.Compat, &compat); err != nil {
		t.Fatalf("compat blob: %v", err)
	}
	if compat["context_window"] != float64(131072) {
		t.Fatalf("stored compat blob was wiped by a compat-less save: %s", row.Compat)
	}

	// An EXPLICIT compat still replaces (the wire contract for whoever
	// sends it — server-side tooling).
	w = e.authedCall(t, http.MethodPut, "/api/admin/models/ollamacloud/m",
		`{"provider_id":"prov-a","name":"m","capabilities":{"vision":true},"priority":5,"compat":{"context_window":9000}}`, s)
	assertStatus(t, w, http.StatusOK, "put model with compat")
	row, err = e.st.GetModel(ctx, "ollamacloud/m")
	if err != nil {
		t.Fatalf("get model: %v", err)
	}
	var explicit map[string]any
	if err := json.Unmarshal(row.Compat, &explicit); err != nil {
		t.Fatalf("explicit compat blob: %v", err)
	}
	if len(explicit) != 1 || explicit["context_window"] != float64(9000) {
		t.Fatalf("explicit compat lost: %s", row.Compat)
	}

	// A compat blob that pins a policy knob is refused — the knob has no
	// writer any more.
	w = e.authedCall(t, http.MethodPut, "/api/admin/models/ollamacloud/m",
		`{"provider_id":"prov-a","name":"m","capabilities":{"vision":true},"priority":5,"compat":{"thinking_handling":"strip"}}`, s)
	if w.Code/100 == 2 {
		t.Fatalf("a policy override in the compat blob was accepted: %d", w.Code)
	}
}
