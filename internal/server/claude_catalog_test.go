package server

// Generated Claude-compatible aliases must follow model row writes live:
// adding a model through the admin API makes its generated alias appear in
// the Claude Code catalog and route; deleting the row removes both.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

func TestServer_ModelWriteReloadsClaudeCatalogAliases(t *testing.T) {
	ctx := context.Background()
	cfg := newConfig(t)

	st, err := storage.Open(cfg.Storage)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.EnsureProvider(ctx, "mock-main", "custom", "Mock Main"); err != nil {
		t.Fatalf("ensure provider: %v", err)
	}

	mock := mockprovider.New(t)
	srv, err := New(&cfg, st, nil,
		WithProvider(mock.Provider("mock-main", providerAllCaps())),
		WithMasterKey(wiringMasterKey(t)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	login := bootstrapAdmin(t, ts)
	_, key, err := authCreateKey(ctx, st)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	catalogIDs := func() map[string]bool {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/models?limit=1000", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("User-Agent", "claude-code/2.1.358")
		req.Header.Set("anthropic-version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body := ensureBodyClosed(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("catalog status %d: %s", resp.StatusCode, body)
		}
		var cat struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &cat); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range cat.Data {
			out[m.ID] = true
		}
		return out
	}

	if ids := catalogIDs(); ids["claude-sim-short"] {
		t.Fatalf("generated alias present before the model row exists: %v", ids)
	}

	// Add the model through the admin API (the console's Models save).
	resp := adminCall(t, ts, http.MethodPut, "/api/admin/models/sim/short",
		`{"provider_id":"mock-main","name":"short","capabilities":{"streaming":true,"tools":true,"thinking":true},"priority":0}`, login)
	if body := ensureBodyClosed(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("put model: status %d, body %s", resp.StatusCode, body)
	}
	if ids := catalogIDs(); !ids["claude-sim-short"] || !ids["sim/short"] {
		t.Fatalf("generated alias missing after model write: %v", ids)
	}

	// The generated alias routes to the model's provider immediately.
	mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"cc","object":"chat.completion","model":"short","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"claude-sim-short","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	cresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cbody := ensureBodyClosed(t, cresp)
	if cresp.StatusCode != http.StatusOK {
		t.Fatalf("chat via generated alias: status %d, body %s", cresp.StatusCode, cbody)
	}
	sawTarget := false
	for _, r := range mock.Requests() {
		if strings.Contains(string(r.Body), `"model":"short"`) {
			sawTarget = true
		}
	}
	if !sawTarget {
		t.Error("upstream did not receive the generated alias target model")
	}

	// Remove the row: both the row and its generated alias disappear live.
	dresp := adminCall(t, ts, http.MethodDelete, "/api/admin/models/sim/short", "", login)
	if body := ensureBodyClosed(t, dresp); dresp.StatusCode != http.StatusOK {
		t.Fatalf("delete model: status %d, body %s", dresp.StatusCode, body)
	}
	if ids := catalogIDs(); ids["claude-sim-short"] || ids["sim/short"] {
		t.Fatalf("model or generated alias survived deletion: %v", ids)
	}
}
