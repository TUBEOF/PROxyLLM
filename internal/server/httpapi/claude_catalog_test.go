package httpapi

// Claude Code model catalog tests (ADR-023): the Anthropic discovery shape
// carries the native rows plus configured Claude-compatible aliases and
// generated aliases for the Claude Code view only, unless the operator turns
// the all-clients setting on. Derived from code.claude.com/docs/en/
// llm-gateway-protocol (checked 2026-12-28, Claude Code 2.1.358): model
// discovery sends User-Agent claude-code/<version>, the client keeps ids
// containing claude or anthropic case-insensitively, and reads id/display_name/
// description.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

func (e *env) syncClaudeCatalog(t *testing.T) {
	t.Helper()
	rows, err := e.store.ListModels(context.Background())
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	ids := make([]string, 0, len(rows))
	for _, m := range rows {
		ids = append(ids, m.ID)
	}
	e.router.SetClaudeModels(ids)
}

func (e *env) getCatalog(t *testing.T, path string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	for k, v := range headers {
		if k == "User-Agent" && v == "" {
			req.Header["User-Agent"] = []string{""}
			continue
		}
		req.Header.Set(k, v)
	}
	return e.do(t, req)
}

type anthropicCatalog struct {
	Data []struct {
		ID          string `json:"id"`
		Type        string `json:"type"`
		DisplayName string `json:"display_name"`
		Description string `json:"description"`
	} `json:"data"`
	FirstID string `json:"first_id"`
	HasMore bool   `json:"has_more"`
	LastID  string `json:"last_id"`
}

func parseAnthropicCatalog(t *testing.T, body string) anthropicCatalog {
	t.Helper()
	var cat anthropicCatalog
	if err := json.Unmarshal([]byte(body), &cat); err != nil {
		t.Fatalf("catalog not JSON: %v (%s)", err, body)
	}
	return cat
}

func catalogIDs(cat anthropicCatalog) map[string]struct {
	display, description string
} {
	out := map[string]struct{ display, description string }{}
	for _, m := range cat.Data {
		out[m.ID] = struct{ display, description string }{m.DisplayName, m.Description}
	}
	return out
}

func (e *env) seedNamedModel(t *testing.T, id, name, providerID string) {
	t.Helper()
	if err := e.store.PutModel(context.Background(), storage.Model{
		ID: id, ProviderID: providerID, Name: name,
		Capabilities: json.RawMessage(`{"streaming":true,"tools":true,"thinking":true}`),
	}); err != nil {
		t.Fatalf("seed model %s: %v", id, err)
	}
}

func setupClaudeCatalogEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.seedNamedModel(t, "sim/short", "Short", "mock-main")
	e.seedNamedModel(t, "sim/slow", "Slow Thinking", "mock-main")
	e.router.SetAliases(map[string]string{
		"claude-sonnet-4-6": "sim/slow",
		"fast":              "sim/short",
		"claude-haiku-*":    "sim/short",
	})
	e.syncClaudeCatalog(t)
	return e
}

var claudeCodeHeaders = map[string]string{
	"User-Agent":        "claude-code/2.1.358",
	"anthropic-version": "2023-06-01",
}

func TestClaudeCatalog_ClaudeCodeGetsNativeConfiguredAndGenerated(t *testing.T) {
	e := setupClaudeCatalogEnv(t)

	status, body := e.getCatalog(t, "/v1/models?limit=1000", claudeCodeHeaders)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body %s", status, body)
	}
	cat := parseAnthropicCatalog(t, body)
	ids := catalogIDs(cat)
	// Native rows stay in the catalog.
	for _, id := range []string{"sim/short", "sim/slow"} {
		if _, ok := ids[id]; !ok {
			t.Errorf("native model %q missing: %v", id, ids)
		}
	}
	// Configured Claude-compatible exact alias is listed; the non-Claude
	// alias and the wildcard pattern are not entries of their own.
	if _, ok := ids["claude-sonnet-4-6"]; !ok {
		t.Errorf("configured alias claude-sonnet-4-6 missing: %v", ids)
	}
	if _, ok := ids["fast"]; ok {
		t.Errorf("non-Claude alias fast must not be listed: %v", ids)
	}
	// Generated alias exists for sim/short (no Claude explicit alias targets
	// it), and is suppressed for sim/slow (claude-sonnet-4-6 targets it).
	if _, ok := ids["claude-sim-short"]; !ok {
		t.Errorf("generated alias claude-sim-short missing: %v", ids)
	}
	if _, ok := ids["claude-sim-slow"]; ok {
		t.Errorf("sim/slow has a Claude-compatible explicit alias; generated duplicate listed: %v", ids)
	}
	for id, entry := range ids {
		if entry.display == "" || entry.description == "" {
			t.Errorf("%s: display_name/description empty: %+v", id, entry)
		}
	}
	// Aliases advertise the target model readably.
	short := ids["claude-sim-short"]
	if !strings.Contains(short.display, "Short") || !strings.Contains(short.description, "sim/short") {
		t.Errorf("generated alias display/description not readable: %+v", short)
	}
	// Entries sorted by id ascending drive first_id/last_id.
	for i := 1; i < len(cat.Data); i++ {
		if cat.Data[i-1].ID >= cat.Data[i].ID {
			t.Errorf("catalog not sorted ascending: %q before %q", cat.Data[i-1].ID, cat.Data[i].ID)
		}
	}
	if cat.FirstID != cat.Data[0].ID || cat.LastID != cat.Data[len(cat.Data)-1].ID || cat.HasMore {
		t.Errorf("envelope = %s/%v/%s, want %s/false/%s",
			cat.FirstID, cat.HasMore, cat.LastID, cat.Data[0].ID, cat.Data[len(cat.Data)-1].ID)
	}
}

func TestClaudeCatalog_NonClaudeClientsUnchangedByDefault(t *testing.T) {
	e := setupClaudeCatalogEnv(t)

	// OpenAI client: native shape and native entries only.
	status, body := e.getCatalog(t, "/v1/models", map[string]string{"User-Agent": "openai-python/1.50"})
	if status != http.StatusOK {
		t.Fatalf("openai status = %d (%s)", status, body)
	}
	var openai struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &openai); err != nil {
		t.Fatal(err)
	}
	if openai.Object != "list" || len(openai.Data) != 2 {
		t.Fatalf("openai default catalog = %s, want the two native rows", body)
	}
	for _, m := range openai.Data {
		if m.ID != "sim/short" && m.ID != "sim/slow" {
			t.Errorf("unexpected OpenAI entry %q", m.ID)
		}
	}

	// Anthropic non-Claude client: native Anthropic shape only.
	status, body = e.getCatalog(t, "/v1/models", map[string]string{
		"User-Agent":        "Anthropic/0.50.0",
		"anthropic-version": "2023-06-01",
	})
	if status != http.StatusOK {
		t.Fatalf("anthropic status = %d (%s)", status, body)
	}
	cat := parseAnthropicCatalog(t, body)
	ids := catalogIDs(cat)
	if len(ids) != 2 || ids["sim/short"].display == "" || ids["sim/slow"].display == "" {
		t.Fatalf("anthropic non-Claude catalog = %v, want native rows only", ids)
	}
	if _, ok := ids["claude-sonnet-4-6"]; ok {
		t.Error("anthropic non-Claude client received alias entry by default")
	}
	if _, ok := ids["claude-sim-short"]; ok {
		t.Error("anthropic non-Claude client received generated alias by default")
	}
}

func TestClaudeCatalog_NoUserAgentAnthropicClientStaysNative(t *testing.T) {
	e := setupClaudeCatalogEnv(t)
	status, body := e.getCatalog(t, "/v1/models", map[string]string{
		"User-Agent":        "",
		"anthropic-version": "2023-06-01",
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d (%s)", status, body)
	}
	ids := catalogIDs(parseAnthropicCatalog(t, body))
	if len(ids) != 2 {
		t.Fatalf("no-UA Anthropic client catalog = %v, want the two native rows only", ids)
	}
	for _, id := range []string{"claude-sim-short", "claude-sonnet-4-6"} {
		if _, ok := ids[id]; ok {
			t.Errorf("no-UA Anthropic client received alias %q by default", id)
		}
	}
}

func TestClaudeCatalog_ClaudeCodeWithoutAnthropicVersionGetsAnthropicShape(t *testing.T) {
	e := setupClaudeCatalogEnv(t)
	status, body := e.getCatalog(t, "/v1/models", map[string]string{
		"User-Agent": "claude-code/2.1.358",
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d (%s)", status, body)
	}
	var doc struct {
		Data    []map[string]any `json:"data"`
		FirstID string           `json:"first_id"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("Claude Code UA without anthropic-version did not answer the Anthropic shape: %v (%s)", err, body)
	}
	ids := catalogIDs(parseAnthropicCatalog(t, body))
	if _, ok := ids["claude-sim-short"]; !ok {
		t.Errorf("Claude Code view without anthropic-version missing generated alias: %v", ids)
	}
	if _, ok := ids["claude-sonnet-4-6"]; !ok {
		t.Errorf("Claude Code view without anthropic-version missing configured alias: %v", ids)
	}
}

func TestClaudeCatalog_AllClientsSettingAddsEntriesToEveryClient(t *testing.T) {
	e := setupClaudeCatalogEnv(t)
	if err := e.store.SetConfigValue(context.Background(), "claude_aliases_all_clients", "1"); err != nil {
		t.Fatal(err)
	}

	// OpenAI client gets duplicates alongside native names.
	status, body := e.getCatalog(t, "/v1/models", map[string]string{"User-Agent": "openai-python/1.50"})
	if status != http.StatusOK {
		t.Fatalf("openai status = %d (%s)", status, body)
	}
	var openai struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &openai); err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, m := range openai.Data {
		found[m.ID] = m.OwnedBy
	}
	if found["sim/short"] != "mock-main" || found["claude-sim-short"] != "mock-main" ||
		found["claude-sonnet-4-6"] != "mock-main" {
		t.Errorf("openai all-clients catalog = %v, want native + generated + configured entries", found)
	}

	// Anthropic non-Claude client gets the same extra entries.
	status, body = e.getCatalog(t, "/v1/models", map[string]string{
		"User-Agent":        "Anthropic/0.50.0",
		"anthropic-version": "2023-06-01",
	})
	if status != http.StatusOK {
		t.Fatalf("anthropic status = %d (%s)", status, body)
	}
	ids := catalogIDs(parseAnthropicCatalog(t, body))
	for _, want := range []string{"sim/short", "claude-sim-short", "claude-sonnet-4-6"} {
		if _, ok := ids[want]; !ok {
			t.Errorf("anthropic all-clients catalog missing %q: %v", want, ids)
		}
	}
}

func TestClaudeCatalog_CodexCatalogDefaultAndAllClients(t *testing.T) {
	e := setupClaudeCatalogEnv(t)
	parse := func(body string) map[string]map[string]any {
		t.Helper()
		var doc struct {
			Models []map[string]any `json:"models"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("catalog not JSON: %v (%s)", err, body)
		}
		out := map[string]map[string]any{}
		for _, m := range doc.Models {
			slug, _ := m["slug"].(string)
			out[slug] = m
		}
		return out
	}

	// Default off: Codex sees only the native catalog.
	status, body := e.getCatalog(t, "/v1/model_catalog", map[string]string{"User-Agent": "codex/0.177"})
	if status != http.StatusOK {
		t.Fatalf("codex status = %d (%s)", status, body)
	}
	models := parse(body)
	if len(models) != 2 {
		t.Fatalf("default codex catalog = %d entries, want 2: %v", len(models), models)
	}
	if _, ok := models["claude-sim-short"]; ok {
		t.Errorf("default codex catalog unexpectedly contains generated alias: %v", models)
	}

	// Setting on: duplicates appear with the full Codex entry shape.
	if err := e.store.SetConfigValue(context.Background(), "claude_aliases_all_clients", "1"); err != nil {
		t.Fatal(err)
	}
	status, body = e.getCatalog(t, "/v1/model_catalog", map[string]string{"User-Agent": "codex/0.177"})
	if status != http.StatusOK {
		t.Fatalf("codex all-clients status = %d (%s)", status, body)
	}
	models = parse(body)
	for _, want := range []string{"sim/short", "sim/slow", "claude-sim-short", "claude-sonnet-4-6"} {
		entry, ok := models[want]
		if !ok {
			t.Errorf("codex all-clients catalog missing %q: %v", want, models)
			continue
		}
		if entry["supported_reasoning_levels"] == nil || entry["model_messages"] == nil ||
			entry["shell_type"] == nil || entry["truncation_policy"] == nil ||
			entry["experimental_supported_tools"] == nil {
			t.Errorf("codex alias entry %q missing required fields: %v", want, entry)
		}
	}
}

func TestClaudeCatalog_UnknownAndUnroutableNotAdvertised(t *testing.T) {
	e := newEnv(t)
	if err := e.store.EnsureProvider(context.Background(), "ghost", "custom", "Ghost"); err != nil {
		t.Fatal(err)
	}
	e.seedNamedModel(t, "sim/short", "Short", "mock-main")
	e.seedNamedModel(t, "ghost/model", "Ghost Model", "ghost")
	e.router.SetAliases(map[string]string{
		"claude-missing": "does/not-exist",
		"claude-ghost":   "ghost/model",
	})
	e.syncClaudeCatalog(t)

	status, body := e.getCatalog(t, "/v1/models", claudeCodeHeaders)
	if status != http.StatusOK {
		t.Fatalf("status = %d (%s)", status, body)
	}
	ids := catalogIDs(parseAnthropicCatalog(t, body))
	if _, ok := ids["claude-missing"]; ok {
		t.Error("alias to an unknown model was advertised")
	}
	if _, ok := ids["claude-ghost"]; ok {
		t.Error("alias to an unroutable model (unregistered provider) was advertised")
	}
	if _, ok := ids["claude-ghost-model"]; ok {
		t.Error("generated alias for an unroutable model was advertised")
	}
	// Native rows are still listed for the normal catalog.
	if _, ok := ids["ghost/model"]; !ok {
		t.Error("native catalog dropped an existing model row")
	}
	if _, ok := ids["claude-sim-short"]; !ok {
		t.Error("routable generated alias missing")
	}
}

func TestClaudeCatalog_GeneratedAliasRoutesToTarget(t *testing.T) {
	e := newEnv(t)
	e.seedNamedModel(t, "sim/short", "sim/short", "mock-main")
	e.seedNamedModel(t, "sim/other", "sim/other", "mock-main")
	e.router.SetAliases(map[string]string{
		"claude-*":        "sim/other",
		"claude-explicit": "sim/other",
	})
	e.syncClaudeCatalog(t)

	// Generated alias beats the matching wildcard and dispatches the target.
	e.mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"cc","object":"chat.completion","model":"sim/short","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	status, body := e.post(t, "/v1/chat/completions", `{"model":"claude-sim-short","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("chat with generated alias: status %d, body %s", status, body)
	}
	saw := ""
	for _, r := range e.mock.Requests() {
		if strings.Contains(string(r.Body), `"model":"sim/short"`) {
			saw = string(r.Body)
		}
	}
	if saw == "" {
		t.Errorf("upstream did not receive the generated alias target; requests = %d", len(e.mock.Requests()))
	}

	// The explicit exact alias still wins over the wildcard.
	if got, ok := e.router.AliasTarget("claude-explicit"); !ok || got != "sim/other" {
		t.Errorf("explicit alias = %q %v, want sim/other", got, ok)
	}
	// An explicit exact alias key is never shadowed by a generated alias.
	if got, ok := e.router.AliasTarget("claude-sim-short"); !ok || got != "sim/short" {
		t.Errorf("generated alias = %q %v, want sim/short", got, ok)
	}
	// A wildcard-only name still resolves through the wildcard.
	if got, ok := e.router.AliasTarget("claude-sonnet-4-6"); !ok || got != "sim/other" {
		t.Errorf("wildcard alias = %q %v, want sim/other", got, ok)
	}
}

func TestClaudeCatalog_CollisionSuffixedAliasRoutesToTarget(t *testing.T) {
	e := newEnv(t)
	e.seedNamedModel(t, "claude-real", "claude-real", "mock-main")
	e.seedNamedModel(t, "real", "real", "mock-main")
	e.syncClaudeCatalog(t)

	sum := sha256.Sum256([]byte("real"))
	alias := "claude-real-" + hex.EncodeToString(sum[:])[:8]
	if got := e.router.GeneratedClaudeAliases()[alias]; got != "real" {
		t.Fatalf("collision-suffixed generated alias %q -> %q, want real (map %v)", alias, got, e.router.GeneratedClaudeAliases())
	}

	e.mock.Enqueue(mockprovider.NewScript().JSONResponse(http.StatusOK,
		`{"id":"cc","object":"chat.completion","model":"real","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, nil))
	status, body := e.post(t, "/v1/chat/completions", `{"model":"`+alias+`","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("chat with collision-suffixed alias: status %d, body %s", status, body)
	}
	saw := false
	for _, r := range e.mock.Requests() {
		if strings.Contains(string(r.Body), `"model":"real"`) {
			saw = true
		}
	}
	if !saw {
		t.Error("upstream did not receive the collision-suffixed alias target model")
	}
}

func TestClaudeCatalog_ResponseIsTimeoutSafe(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 50; i++ {
		e.seedNamedModel(t, fmt.Sprintf("sim/model-%02d", i), fmt.Sprintf("Model %d", i), "mock-main")
	}
	e.syncClaudeCatalog(t)

	start := time.Now()
	status, body := e.getCatalog(t, "/v1/models?limit=1000", claudeCodeHeaders)
	elapsed := time.Since(start)
	if status != http.StatusOK {
		t.Fatalf("status = %d (%s)", status, body)
	}
	if elapsed > time.Second {
		t.Errorf("catalog took %v; Claude Code's discovery timeout is 3s and the handler must not call upstreams", elapsed)
	}
	if n := len(e.mock.Requests()); n != 0 {
		t.Errorf("catalog made %d upstream requests, want 0", n)
	}
}
