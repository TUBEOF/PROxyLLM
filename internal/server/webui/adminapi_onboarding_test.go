package webui

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

// The wizard's status is recomputed from the live lists: a fresh instance
// needs setup, a configured one does not, and the persisted progress never
// overrides the counts.
func TestOnboarding_StatusAndProgress(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()

	get := func() onboardingResponseDTO {
		t.Helper()
		w := e.authedCall(t, http.MethodGet, "/api/admin/onboarding", "", s)
		assertStatus(t, w, http.StatusOK, "onboarding status")
		var got onboardingResponseDTO
		decodeJSON(t, w, &got)
		return got
	}

	fresh := get()
	if !fresh.NeedsSetup {
		t.Fatal("a fresh instance must need setup")
	}
	if fresh.HasState {
		t.Fatal("a fresh instance must not carry persisted onboarding state")
	}
	if fresh.Counts.Providers != 0 || fresh.Counts.Models != 0 || fresh.Counts.ClientKeys != 0 {
		t.Fatalf("fresh counts = %+v, want zero", fresh.Counts)
	}

	if err := e.api.store.PutProvider(ctx, storage.Provider{
		ID: "acc1", Type: "ollama-cloud", Name: "Ollama",
	}); err != nil {
		t.Fatalf("provider: %v", err)
	}
	if err := e.api.store.PutModel(ctx, storage.Model{
		ID: "ollama-cloud/model", ProviderID: "acc1", Name: "model",
		Origin: storage.ModelSyncedOrigin,
	}); err != nil {
		t.Fatalf("model: %v", err)
	}
	if w := e.authedCall(t, http.MethodPost, "/api/admin/keys", `{"name":"setup"}`, s); w.Code != http.StatusOK {
		t.Fatalf("key: HTTP %d", w.Code)
	}

	configured := get()
	if configured.NeedsSetup {
		t.Fatalf("a configured instance must not need setup: %+v", configured)
	}
	if configured.Counts.LLMProviders != 1 || configured.Counts.Models != 1 || configured.Counts.ClientKeys != 1 {
		t.Fatalf("counts = %+v, want 1 llm / 1 model / 1 key", configured.Counts)
	}

	w := e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"completed":["provider","model","web_tools","fallbacks","key","connect"],"dismissed":false}`, s)
	assertStatus(t, w, http.StatusOK, "onboarding put")
	progress := get()
	if len(progress.State.Completed) != 6 || progress.State.Version != storage.OnboardingStateVersion {
		t.Fatalf("state = %+v, want the six completed steps", progress.State)
	}
	if !progress.HasState {
		t.Fatal("a written state must be reported as present")
	}

	w = e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"completed":["not-a-step"]}`, s)
	assertStatus(t, w, http.StatusBadRequest, "unknown step")

	w = e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"dismissed":true}`, s)
	assertStatus(t, w, http.StatusOK, "dismiss")
	if get().NeedsSetup {
		t.Fatal("a dismissed wizard must not reopen on its own")
	}
}

// A dismissed or completed wizard is final: a write that would return it to
// progress is refused with a conflict, and the stored state stays final.
func TestPutOnboarding_CannotClearDismissed(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "admin")

	get := func() onboardingResponseDTO {
		t.Helper()
		w := e.authedCall(t, http.MethodGet, "/api/admin/onboarding", "", s)
		assertStatus(t, w, http.StatusOK, "onboarding status")
		var got onboardingResponseDTO
		decodeJSON(t, w, &got)
		return got
	}

	w := e.authedCall(t, http.MethodPut, "/api/admin/onboarding", `{"dismissed":true}`, s)
	assertStatus(t, w, http.StatusOK, "dismiss")
	if !get().State.Dismissed {
		t.Fatal("the dismissal must be stored")
	}

	w = e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"completed":[],"dismissed":false,"completed_at":0}`, s)
	assertStatus(t, w, http.StatusConflict, "reopen dismissed")
	var refusal struct {
		Error string `json:"error"`
	}
	decodeJSON(t, w, &refusal)
	if !strings.Contains(refusal.Error, "final") {
		t.Fatalf("refusal = %q, want a message naming the final state", refusal.Error)
	}
	if st := get().State; !st.Dismissed || st.CompletedAt != 0 {
		t.Fatalf("state = %+v, want the dismissal intact", st)
	}

	// A final state may move between final shapes, but never leave them.
	w = e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"completed":["done"],"dismissed":false,"completed_at":123}`, s)
	assertStatus(t, w, http.StatusOK, "complete after dismiss")
	if st := get().State; st.CompletedAt != 123 || st.Dismissed {
		t.Fatalf("state = %+v, want the completion stored", st)
	}

	w = e.authedCall(t, http.MethodPut, "/api/admin/onboarding",
		`{"completed":["provider"],"dismissed":false,"completed_at":0}`, s)
	assertStatus(t, w, http.StatusConflict, "reopen completed")
	if st := get().State; st.CompletedAt != 123 {
		t.Fatalf("completed_at = %d, want 123 after the refused write", st.CompletedAt)
	}
}
