package server

// The account usage-window wiring (internal/server/providers.go
// accountUsageWindow, wired into the executor as cfg.QuotaWindow): a
// 429 whose wording names an exhausted Ollama Cloud usage window cools the
// account until the usage snapshot's stored reset — not until the hourly
// re-probe — so a request while the window is open is served by the chain's
// other entry without ever reaching the exhausted account again.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/provider/ollamacloud"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// TestServer_UsageWindowCoolsTheAccountUntilItsStoredReset — the wiring end
// to end: the upstream rejects with the exhaustion wording, the executor
// looks the named window up in the account usage snapshot and cools the
// account to exactly that snapshot's reset, and a follow-up request rides
// the other chain entry only.
func TestServer_UsageWindowCoolsTheAccountUntilItsStoredReset(t *testing.T) {
	ctx := context.Background()
	cfg := newConfig(t)

	st, err := storage.Open(cfg.Storage)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	serving := mockprovider.New(t)
	servingUpstream := serving.Provider("mock-b", providerAllCaps())

	// The quota account rides the real ollama-cloud provider type: the
	// exhaustion reading belongs to that type's QuotaExhausted surface, the
	// wiring under test only has a job when a provider reports a window key.
	var quotaHits int64
	quotaUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&quotaHits, 1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"you have reached your session usage limit, upgrade for higher limits"}`))
	}))
	defer quotaUpstream.Close()
	quota := ollamacloud.New("quota-a", quotaUpstream.URL, "quota-key", provider.Capabilities{Streaming: true, Tools: true})

	for _, p := range []struct {
		id, typ string
	}{
		// Store rows are metadata only (models, routing): the "custom" type
		// is deliberately not store-constructable, so the live providers ride
		// WithProvider below — quota-a IS a real ollama-cloud provider, wired
		// against the scripted upstream.
		{"quota-a", "custom"},
		{"mock-b", "custom"},
	} {
		if err := st.EnsureProvider(ctx, p.id, p.typ, p.id); err != nil {
			t.Fatalf("ensure provider %s: %v", p.id, err)
		}
		if err := st.PutModel(ctx, storage.Model{
			ID: p.id + "/chat-model", ProviderID: p.id, Name: "chat-model",
		}); err != nil {
			t.Fatalf("put model %s: %v", p.id, err)
		}
	}
	if err := st.PutRoutingRule(ctx, storage.RoutingRule{
		ID: "r1", MatchModel: "quota-a/chat-model",
		Chain: []string{"quota-a", "mock-b"}, Priority: 100, Enabled: true,
	}); err != nil {
		t.Fatalf("put rule: %v", err)
	}

	// The open usage window the snapshot names: the reset is inside the test's
	// horizon but NOT inside the hourly re-probe, so the stored reset and the
	// re-probe default are far enough apart to tell apart.
	resetAt := time.Now().Add(20 * time.Minute)
	if err := st.PutAccountUsage(ctx, "quota-a", storage.AccountUsageBlob{
		SchemaVersion: storage.AccountUsageSchemaVersion,
		Windows: []storage.UsageWindow{{
			Key: "session", ResetAt: resetAt.Unix(),
		}},
	}); err != nil {
		t.Fatalf("put usage blob: %v", err)
	}

	srv, err := New(&cfg, st, nil,
		WithProvider(quota),
		WithProvider(servingUpstream),
		WithMasterKey(wiringMasterKey(t)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	_, key, err := authCreateKey(ctx, st)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	chatOnce := func() (int, string) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"quota-a/chat-model","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, ensureBodyClosed(t, resp)
	}

	// Turn 1: the quota account rejects with the exhaustion wording; the chain
	// fails over and mock-b serves.
	serving.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c1","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"turn-1"},"finish_reason":"stop"}]}`, nil))
	status, body := chatOnce()
	if status != http.StatusOK || !strings.Contains(body, "turn-1") {
		t.Fatalf("turn 1: status %d, body %s (want mock-b to serve behind the exhausted account)", status, body)
	}
	if got := atomic.LoadInt64(&quotaHits); got != 1 {
		t.Fatalf("quota-a received %d request(s) on turn 1, want 1 (the exhaust 429 itself)", got)
	}
	if got := len(serving.Requests()); got != 1 {
		t.Errorf("mock-b received %d request(s) on turn 1, want 1", got)
	}

	// Turn 2: the account's cooldown ends at the usage snapshot's reset —
	// read through the same HealthSnapshot the Quota card shows — so the
	// account stays out of the chain and mock-b serves again. Without the
	// window lookup the cooldown is the hourly re-probe instead, which is not
	// this snapshot's reset.
	serving.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"c2","object":"chat.completion","model":"chat-model","choices":[{"index":0,"message":{"role":"assistant","content":"turn-2"},"finish_reason":"stop"}]}`, nil))
	status, body = chatOnce()
	if status != http.StatusOK || !strings.Contains(body, "turn-2") {
		t.Fatalf("turn 2: status %d, body %s", status, body)
	}
	if got := atomic.LoadInt64(&quotaHits); got != 1 {
		t.Errorf("quota-a received %d request(s) after turn 1, want 1 (the open usage window must keep the account out of the chain)", got)
	}
	if got := len(serving.Requests()); got != 2 {
		t.Errorf("mock-b received %d request(s) after turn 2, want 2", got)
	}

	// The Quota card's cooldown mirrors the executor's: the account cools to
	// the stored window reset, not to the hourly re-probe.
	login := bootstrapAdmin(t, ts)
	resp := adminCall(t, ts, http.MethodGet, "/api/admin/accounts/usage", "", login)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("accounts/usage: status %d", resp.StatusCode)
	}
	var payload struct {
		Accounts []struct {
			AccountID string `json:"account_id"`
			Cooldown  *struct {
				QuotaUntil int64 `json:"quota_until"`
			} `json:"cooldown"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(ensureBodyClosed(t, resp)), &payload); err != nil {
		t.Fatalf("decode accounts/usage: %v", err)
	}
	found := false
	for _, c := range payload.Accounts {
		if c.AccountID != "quota-a" {
			continue
		}
		found = true
		if c.Cooldown == nil || c.Cooldown.QuotaUntil == 0 {
			t.Fatalf("quota-a card = %+v, want an active quota cooldown", c)
		}
		got := c.Cooldown.QuotaUntil
		if diff := resetAt.Unix() - got; diff < -90 || diff > 90 {
			t.Errorf("quota_until = %d (%s), want ≈ the stored window reset %d (%s) — the hourly re-probe would land over an hour later",
				got, time.Unix(got, 0).UTC(), resetAt.Unix(), resetAt)
		}
	}
	if !found {
		t.Fatal("accounts/usage has no quota-a card")
	}
}
