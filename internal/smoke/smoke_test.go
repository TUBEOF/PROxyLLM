package smoke

// ENV-gated live smoke tests:
// PROXYLLM_SMOKE=1 opts in — they SKIP by default and NEVER run in the
// default CI suite. They pin the two wire details the docs leave open:
//
//   - the Codex refresh-grant body at {issuer}/oauth/token and
//     the ChatGPT backend request shape at {backend}/codex/responses
//     — the provider mirrors the authorization-code grant shape;
//     the smoke verifies it against the LIVE issuer and reports the
//     observed shape so findings become pinned notes.
//   - the Ollama native stream wire format — NDJSON lines with
//     done/done_reason — against a LIVE Ollama endpoint
//     (PROXYLLM_SMOKE_OLLAMA_URL, default the local
//     http://localhost:11434).
//
// Credentials come exclusively from ENV (never files, never config):
//   - the Codex smoke needs PROXYLLM_SMOKE_CODEX_REFRESH_TOKEN (a real
//     refresh token) and optionally PROXYLLM_SMOKE_CODEX_ISSUER (default
//     https://auth.openai.com) + PROXYLLM_SMOKE_CODEX_BACKEND (default
//     https://chatgpt.com/backend-api). The refresh token is used ONLY to
//     exercise the rotation; the smoke never logs it.
//   - the Ollama smoke needs an Ollama instance; the local default needs no key.
//     PROXYLLM_SMOKE_OLLAMA_MODEL picks the model (default: first tag
//     from /api/tags), PROXYLLM_SMOKE_OLLAMA_KEY the bearer.
//
// Smoke discipline: these tests NEVER assert on opaque token values and
// never echo raw upstream bodies; failures print status codes and decoded
// field names only (the redaction doctrine applies to smokes too).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/provider/codex"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/tools/ollamaweb"
	"github.com/tubeof/proxyllm/internal/translate/ir"
	"github.com/tubeof/proxyllm/internal/translate/ollama"
	"github.com/tubeof/proxyllm/internal/translate/openai"
)

// smokeEnabled reports whether the operator opted in (never default).
func smokeEnabled(t *testing.T) bool {
	t.Helper()
	if os.Getenv("PROXYLLM_SMOKE") != "1" {
		t.Skip("live smoke disabled: set PROXYLLM_SMOKE=1 (never enabled in default CI)")
		return false
	}
	return true
}

// smokeEnv reads one ENV var, skipping when unset. Empty value counts as
// unset — a smoke that needs a credential must not silently run without
// it.
func smokeEnv(t *testing.T, name, def string) string {
	t.Helper()
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		if def == "" {
			t.Skipf("%s not set — set it to run this smoke", name)
		}
		return def
	}
	return v
}

// smokeHTTPClient is a short-leashed client: live endpoints answer fast
// or the smoke fails instead of hanging the suite.
func smokeHTTPClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second}
}

// newSmokeStore opens the encrypted production store in a temp dir with a
// fixed test-only envelope key, so the token triple rides the exact
// production persistence path.
func newSmokeStore(t *testing.T) *storage.Store {
	t.Helper()
	const keyHex = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	key, _, err := storage.LoadMasterKey(keyHex, true, "")
	if err != nil {
		t.Fatalf("smoke master key: %v", err)
	}
	envelope, err := storage.NewEnvelope(key)
	if err != nil {
		t.Fatalf("smoke envelope: %v", err)
	}
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("smoke store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.SetEnvelope(envelope)
	return st
}

// smokeChatRequest is the minimal request used for the Codex backend smoke
// (the provider's own encoder turns it into the production Responses
// shape).
func smokeChatRequest() ir.Request {
	return ir.Request{
		Model:     "gpt-5",
		MaxTokens: 64,
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "Reply with exactly: hello"}}},
		},
	}
}

// ---------------------------------------------------------------------------
// Codex refresh grant + ChatGPT backend request shape
// ---------------------------------------------------------------------------

// newSmokeCodexAuth seeds the token store exactly like a completed browser
// login — only the refresh token is present; access/id tokens arrive on
// rotation — and builds the OAuth client against the live issuer.
func newSmokeCodexAuth(t *testing.T) codex.Auth {
	t.Helper()
	refreshToken := smokeEnv(t, "PROXYLLM_SMOKE_CODEX_REFRESH_TOKEN", "")
	issuer := smokeEnv(t, "PROXYLLM_SMOKE_CODEX_ISSUER", "https://auth.openai.com")

	st := newSmokeStore(t)
	if err := st.PutProviderTokens(context.Background(), storage.ProviderToken{
		ProviderID: "smoke-codex",
		Kind:       codex.KindRefreshToken,
		Secret:     []byte(refreshToken),
	}); err != nil {
		t.Fatalf("seed refresh token: %v", err)
	}
	return codex.NewAuthClient(codex.AuthConfig{
		Issuer:     issuer,
		HTTP:       smokeHTTPClient(),
		Store:      st,
		ProviderID: "smoke-codex",
	})
}

// TestSmoke_CodexRefreshGrant verifies the refresh-grant hypothesis
// (mirror the authorization-code grant at {issuer}/oauth/token)
// against the LIVE issuer. A failure here means the documented hypothesis
// is wrong — the finding must be escalated and reported, not worked
// around in the test.
func TestSmoke_CodexRefreshGrant(t *testing.T) {
	if !smokeEnabled(t) {
		return
	}
	auth := newSmokeCodexAuth(t)
	ctx := context.Background()

	// The hypothesis under test: the mirrored grant rotates the pair.
	if err := auth.Refresh(ctx); err != nil {
		t.Fatalf("Codex refresh grant rejected by live issuer: %v\n"+
			"the mirrored grant shape does not match the live issuer — escalate, do not adapt the test",
			err)
	}

	// Rotation must have persisted a fresh access token (lazy read
	// path now short-circuits on a valid, un-expired token).
	tok, err := auth.AccessToken(ctx)
	if err != nil {
		t.Fatalf("access token after rotation: %v", err)
	}
	if tok.Access == "" {
		t.Fatal("access token empty after successful rotation")
	}
	if tok.AccountID == "" {
		t.Error("account id empty — the id_token chatgpt_account_id claim was not extractable")
	}
}

// TestSmoke_CodexBackendShape verifies the backend request shape: a
// rotated access token performs a minimal STREAMED request against the LIVE
// ChatGPT backend (the backend rejects a non-streaming body —
// {"detail":"Stream must be set to true"} — and Complete assembles the
// streamed round trip) and gets a protocol answer (never a transport failure
// or silent hang) — pinning that the backend accepts the mirror headers
// (Originator/User-Agent/Chatgpt-Account-Id).
func TestSmoke_CodexBackendShape(t *testing.T) {
	if !smokeEnabled(t) {
		return
	}
	backend := smokeEnv(t, "PROXYLLM_SMOKE_CODEX_BACKEND", "https://chatgpt.com/backend-api")
	auth := newSmokeCodexAuth(t)
	ctx := context.Background()

	if err := auth.Refresh(ctx); err != nil {
		t.Fatalf("prerequisite rotation failed: %v", err)
	}

	p := codex.New(codex.ProviderConfig{
		ID:      "smoke-codex",
		BaseURL: backend,
		Capabilities: provider.Capabilities{
			Streaming: true, Tools: true, Vision: true,
			WebSearch: true, WebFetch: true, CodeExecution: true, Thinking: true,
		},
		Auth: auth,
		HTTP: smokeHTTPClient(),
	})

	resp, err := p.Complete(ctx, smokeChatRequest())
	if err != nil {
		// Distinguish the two failure families (escalation needs the
		// right hypothesis to falsify): a live backend ANSWERING with an
		// unexpected shape (UpstreamError with an HTTP status) falsifies the
		// mirrored request shape; an error WITHOUT one is a
		// transport/network failure (offline, DNS, TLS) and says nothing
		// about the shape hypothesis.
		var upErr *provider.UpstreamError
		if errors.As(err, &upErr) && upErr.HTTPStatus > 0 {
			t.Fatalf("Codex backend answered HTTP %d — the mirrored backend shape does not match the live backend; escalate", upErr.HTTPStatus)
		}
		t.Fatalf("Codex backend request failed before any HTTP answer (transport failure or credential rotation failure): %v\n"+
			"this is not a shape mismatch — check reachability and the refresh token before escalating the shape hypothesis", err)
	}
	if len(resp.Content) == 0 {
		t.Error("backend answer carries no content parts")
	}
}

// ---------------------------------------------------------------------------
// Ollama native stream wire format
// ---------------------------------------------------------------------------

// TestSmoke_OllamaNativeStream pins the native /api/chat NDJSON wire
// format: every line a standalone JSON object, the final line
// carrying done:true + done_reason + full usage counts. The smoke records
// the observed done_reason value so the residual risk (unknown value
// strings) is pinned by observation, not assumption.
func TestSmoke_OllamaNativeStream(t *testing.T) {
	if !smokeEnabled(t) {
		return
	}
	base := smokeEnv(t, "PROXYLLM_SMOKE_OLLAMA_URL", "http://localhost:11434")
	model := os.Getenv("PROXYLLM_SMOKE_OLLAMA_MODEL")
	if model == "" {
		model = firstOllamaTag(t, base)
	}

	reqBody, err := ollama.Codec{}.EncodeRequest(ir.Request{
		Model:     model,
		MaxTokens: 64,
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "Reply with exactly: hello"}}},
		},
		Stream: true,
	})
	if err != nil {
		t.Fatalf("encode /api/chat request: %v", err)
	}

	httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/api/chat", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatalf("build /api/chat request: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key := os.Getenv("PROXYLLM_SMOKE_OLLAMA_KEY"); key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := smokeHTTPClient().Do(httpReq)
	if err != nil {
		t.Fatalf("live /api/chat POST: %v (is Ollama running at %s?)", err, base)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live /api/chat status %d — expected 200 (model %q available?)", resp.StatusCode, model)
	}

	// Decode through the production NDJSON stream machine and pin the wire
	// facts by observation: terminal done:true + done_reason + usage.
	dec := ollama.NewStreamDecoder(resp.Body)
	var sawTerminal bool
	var doneReason string
	var finalUsage ir.Usage
	for {
		ev, err := dec.Read(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("NDJSON stream decode: %v — the pinned wire assumptions do not match the live stream; escalate", err)
		}
		if ev.Type == ir.MessageDelta && ev.MessageDelta != nil {
			sawTerminal = true
			doneReason = string(ev.MessageDelta.StopReason)
			finalUsage = ev.MessageDelta.Usage
		}
	}
	if !sawTerminal {
		t.Fatal("stream ended without a terminal message_delta (done:true frame)")
	}
	t.Logf("Ollama native stream pinned: done_reason=%q usage input/output=%d/%d", doneReason, finalUsage.InputTokens, finalUsage.OutputTokens)
}

// firstOllamaTag picks the first model tag from /api/tags so the
// smoke runs against whatever the local instance hosts.
func firstOllamaTag(t *testing.T, base string) string {
	t.Helper()
	resp, err := smokeHTTPClient().Get(base + "/api/tags")
	if err != nil {
		t.Skipf("no Ollama at %s (%v) — set PROXYLLM_SMOKE_OLLAMA_URL to a live instance", base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Skipf("/api/tags status %d at %s — instance not usable", resp.StatusCode, base)
	}
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tags); err != nil {
		t.Skipf("/api/tags decode: %v", err)
	}
	if len(tags.Models) == 0 {
		t.Skip("no models hosted at the smoke instance — pull one or set PROXYLLM_SMOKE_OLLAMA_MODEL")
	}
	return tags.Models[0].Name
}

// TestSmoke_OllamaCloudOpenAIStream pins the production ollama-cloud path
// (since 2026-09-22 the OpenAI-compat /v1/chat/completions surface, the
// 2026-09-22 rendering-bug fix) against the live cloud endpoint. Requires
// PROXYLLM_SMOKE_OLLAMA_CLOUD_KEY. Records the terminal usage and whether
// the live model interleaved reasoning, so the wire facts stay pinned by
// observation, not assumption.
func TestSmoke_OllamaCloudOpenAIStream(t *testing.T) {
	if !smokeEnabled(t) {
		return
	}
	key := smokeEnv(t, "PROXYLLM_SMOKE_OLLAMA_CLOUD_KEY", "")
	model := os.Getenv("PROXYLLM_SMOKE_OLLAMA_CLOUD_MODEL")
	if model == "" {
		model = "gpt-oss:20b"
	}

	reqBody, err := openai.Codec{}.EncodeRequest(ir.Request{
		Model:     model,
		MaxTokens: 64,
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "Reply with exactly: hello"}}},
		},
		Stream: true,
	})
	if err != nil {
		t.Fatalf("encode /v1/chat/completions request: %v", err)
	}

	httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"https://ollama.com/v1/chat/completions", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatalf("build /v1/chat/completions request: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+key)

	resp, err := smokeHTTPClient().Do(httpReq)
	if err != nil {
		t.Fatalf("live ollama.com/v1 POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live ollama.com/v1 status %d — expected 200 (model %q available? key valid?)", resp.StatusCode, model)
	}

	// Decode through the production OpenAI stream machine.
	dec := openai.NewStreamDecoder(resp.Body)
	var sawTerminal bool
	var finalUsage ir.Usage
	textBlocks, thinkBlocks := 0, 0
	for {
		ev, err := dec.Read(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("SSE stream decode: %v — the pinned wire assumptions (data-only SSE, reasoning buffering) do not match the live stream; escalate", err)
		}
		if ev.Type == ir.BlockStart {
			switch ev.Part.(type) {
			case ir.TextPart:
				textBlocks++
			case ir.ThinkingPart:
				thinkBlocks++
			}
		}
		if ev.Type == ir.MessageDelta && ev.MessageDelta != nil {
			sawTerminal = true
			finalUsage = ev.MessageDelta.Usage
		}
	}
	if !sawTerminal {
		t.Fatal("stream ended without a terminal message_delta")
	}
	if textBlocks > 1 {
		t.Errorf("live stream opened %d text blocks — interleaved reasoning fragmented the text (the rendering bug shape)", textBlocks)
	}
	t.Logf("ollama-cloud /v1 pinned: text_blocks=%d thinking_blocks=%d usage in/out=%d/%d",
		textBlocks, thinkBlocks, finalUsage.InputTokens, finalUsage.OutputTokens)
}

// TestSmoke_OllamaCloudWebTools pins the hosted Ollama web-tool API — the
// second backend behind the emulated web_search/web_fetch (ADR-015 addendum,
// read 2026-10-11). Requires PROXYLLM_SMOKE_OLLAMA_CLOUD_KEY. It verifies the
// three facts the adapter is built on, which the docs alone cannot pin:
//   - POST /api/web_search answers {results:[{title,url,content}]};
//   - POST /api/web_fetch answers {title,content,links} — and links may be
//     NULL, not an empty array;
//   - the search endpoint honors no domain filters, so the adapter must refuse
//     a filtered search rather than return unfiltered results.
func TestSmoke_OllamaCloudWebTools(t *testing.T) {
	if !smokeEnabled(t) {
		return
	}
	key := smokeEnv(t, "PROXYLLM_SMOKE_OLLAMA_CLOUD_KEY", "")
	base := smokeEnv(t, "PROXYLLM_SMOKE_OLLAMA_CLOUD_URL", "https://ollama.com")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	emu := ollamaweb.NewEmulator(base, key, smokeHTTPClient())

	items, err := emu.Search(ctx, "ollama web search api", ir.ServerToolConfig{})
	if err != nil {
		t.Fatalf("web_search against the live endpoint: %v", err)
	}
	if len(items) == 0 {
		t.Error("web_search returned no results")
	}
	for _, it := range items {
		if it.URL == "" || it.Title == "" {
			t.Errorf("search item missing url/title: %+v", it)
		}
	}
	t.Logf("web_search: %d result(s), first url=%s", len(items), items[0].URL)

	page, err := emu.Fetch(ctx, "https://ollama.com", ir.ServerToolConfig{})
	if err != nil {
		t.Fatalf("web_fetch against the live endpoint: %v", err)
	}
	if page == nil || page.Data == "" {
		t.Fatalf("web_fetch returned no content: %+v", page)
	}
	// The document-block semantics the Anthropic wire shape expects.
	if page.Source != "text" || page.MediaType != "text/plain" {
		t.Errorf("source/media_type = %q/%q, want text/text/plain", page.Source, page.MediaType)
	}
	t.Logf("web_fetch: title=%q, %d byte(s) of text", page.Title, len(page.Data))

	// A filtered search must NOT answer: unfiltered results for a request that
	// asked for a filter would be silently wrong.
	if _, err := emu.Search(ctx, "ollama", ir.ServerToolConfig{AllowedDomains: []string{"example.com"}}); !errors.Is(err, ollamaweb.ErrDomainFiltersUnsupported) {
		t.Errorf("filtered search err = %v, want ErrDomainFiltersUnsupported", err)
	}
}
