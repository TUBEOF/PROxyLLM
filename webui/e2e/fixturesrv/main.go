// Command fixturesrv serves a fully-seeded PROxyLLM instance for the
// Playwright visual regression suite.
//
// It is a REAL assembly — no network mocking: the embedded SPA, the real
// admin API, a real PostgreSQL store seeded through the public storage APIs,
// and the real session/CSRF auth. The tests exercise the same code path a
// browser operator sees.
//
// The server is started by playwright.config.ts (webServer) and is NOT
// part of `go build ./cmd/...` deployments.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/server"
	"github.com/tubeof/proxyllm/internal/server/httpapi"
	"github.com/tubeof/proxyllm/internal/storage"
)

// seedAdmin credentials — fixed values so the Playwright login helper can
// type them; the store is disposable, this binary never runs outside CI
// and the local dev loop.
const (
	seedAdminUser = "admin"
	seedAdminPass = "proxyllm-e2e" //nolint:gosec // fixture seed for the disposable test store, not a real credential
)

func pctPtr(v float64) *float64 { return &v }

func main() {
	addr := flag.String("addr", "127.0.0.1:4173", "listen address")
	dbURL := flag.String("db", "", "PostgreSQL DSN (default: DATABASE_URL, else the local development instance)")
	seedData := flag.Bool("seed", true, "seed representative data (false = empty-state store, only the admin account)")
	flag.Parse()

	if err := run(*addr, *dbURL, *seedData); err != nil {
		fmt.Fprintln(os.Stderr, "fixturesrv:", err)
		os.Exit(1)
	}
}

func run(addr, dbURL string, seedData bool) error {
	if dbURL == "" {
		dbURL = pgtest.BaseURL()
	}
	// Every run seeds a brand-new schema: the fixture asserts on exact rows,
	// so it must never inherit a previous run's state.
	schema, dsn, err := pgtest.NewSchema(dbURL)
	if err != nil {
		return err
	}
	defer func() { _ = pgtest.DropSchema(dbURL, schema) }()

	dataDir, err := os.MkdirTemp("", "proxyllm-fixturesrv-data-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dataDir) }()

	cfg := config.Default()
	cfg.Server.Addr = addr
	cfg.Storage.URL = dsn
	cfg.Storage.DataDir = dataDir

	// Fixed master key: the fixture store is disposable and local-only, so
	// a deterministic 32-byte key keeps runs reproducible (the same seed
	// encrypts to comparable rows) without weakening anything real.
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}

	store, err := storage.Open(cfg.Storage)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	envelope, err := storage.NewEnvelope(masterKey)
	if err != nil {
		return err
	}
	store.SetEnvelope(envelope)
	// Production installs the client-key hasher from the same master key
	// (cmd/proxyllm); without it the store refuses to hash a client key —
	// the keys page's display-once create would answer 400.
	store.SetKeyHasher(storage.NewKeyHasher(masterKey))

	if err := seed(context.Background(), store, seedData); err != nil {
		return err
	}

	srv, err := server.New(cfg, store, slog.Default(),
		server.WithMasterKey(masterKey),
		// The scripted test-model provider: the Models page's
		// Test button hits it with a "Sag OK" complete — deterministic
		// "OK" answer, no live upstream, no wall-clock state (latency is
		// measured but not rendered in the badge).
		server.WithProvider(&fixtureTestProvider{}),
	)
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           fixtureControls(srv, store),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Shut down cleanly so the deferred schema drop runs even when the
	// Playwright runner terminates the process with SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	fmt.Fprintf(os.Stderr, "fixturesrv: listening on http://%s (admin %q / %q)\n",
		addr, seedAdminUser, seedAdminPass)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// fixtureControls puts the test-only control routes in front of the real
// handler. The suite shares one fixture server and the onboarding entry is
// global, so a spec that needs the first-run state clears it here and
// restores the seeded state afterwards through the admin API.
func fixtureControls(next http.Handler, store *storage.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /__fixture__/onboarding/clear", func(w http.ResponseWriter, r *http.Request) {
		if err := store.DeleteOnboardingState(r.Context()); err != nil {
			http.Error(w, "clear onboarding state", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", next)
	return mux
}

// seed fills the store: the admin account always (login must work), and —
// with seedData — a deterministic, representative dataset: providers,
// models with compat policies, routing rules, client keys, usage rows,
// request logs with route traces, and settings. Seeded runs render real
// data on every console route; the empty-state spec runs against seed=false.
func seed(ctx context.Context, store *storage.Store, seedData bool) error {
	// Admin: same hasher the bootstrap endpoint uses, so login exercises
	// the real Argon2id verify path.
	hash, err := storage.NewArgon2Hasher().Hash(seedAdminPass)
	if err != nil {
		return fmt.Errorf("seed admin: %w", err)
	}
	if err := store.CreateAdmin(ctx, "adm-fixture", seedAdminUser, hash); err != nil {
		return fmt.Errorf("seed admin: %w", err)
	}

	if !seedData {
		return nil
	}

	// Providers (storage rows; the visual suite only drives the admin API,
	// so no live provider registration is needed). Type strings match the
	// provider-type catalog (providertypes.go). ADR-009: multiple accounts
	// per type — the accounts list and card counts render real state.
	for _, p := range []storage.Provider{
		{ID: "prv-codex", Type: "codex-oauth", Name: "Work account"},
		{ID: "prv-codex-2", Type: "codex-oauth", Name: "Personal account"},
		{ID: "prv-ollama", Type: "ollama-cloud", Name: "Ollama key 1"},
		{ID: "prv-ollama-2", Type: "ollama-cloud", Name: "Ollama key 2"},
		// Custom rows are display fixtures only (no endpoint, never
		// constructed); each still carries its model-identity tag, as the
		// write boundary requires.
		{ID: "prv-openai", Type: "custom-openai", Name: "Custom OpenAI-compatible",
			Config: json.RawMessage(`{"tag":"generic-openai"}`)},
		{ID: "prv-firecrawl", Type: "firecrawl", Name: "Firecrawl key 1"},
		{ID: "prv-test", Type: "custom-openai", Name: "Test target",
			Config: json.RawMessage(`{"tag":"test"}`)},
	} {
		if err := store.PutProvider(ctx, p); err != nil {
			return fmt.Errorf("seed provider %s: %w", p.ID, err)
		}
	}
	// Credentials: the connected accounts carry sealed token rows (the
	// accounts table renders the badge from their presence); one codex
	// draft stays credential-less to exercise "Sign-in required".
	for _, id := range []string{"prv-codex", "prv-ollama", "prv-ollama-2"} {
		if err := store.PutProviderTokens(ctx, storage.ProviderToken{
			ProviderID: id, Kind: "access_token", Secret: []byte("fixture-token"),
		}); err != nil {
			return fmt.Errorf("seed token %s: %w", id, err)
		}
	}

	// ADR-009: shared type settings (codex issuer) + the global routing
	// strategy, both through the same KV surface the admin API writes.
	if err := store.PutProviderTypeSettings(ctx, map[string]json.RawMessage{
		"codex-oauth": json.RawMessage(`{"issuer":"https://auth.openai.com"}`),
	}); err != nil {
		return fmt.Errorf("seed type settings: %w", err)
	}
	if err := store.SetRoutingStrategy(ctx, "round_robin"); err != nil {
		return fmt.Errorf("seed routing strategy: %w", err)
	}
	// The fixture's log/usage timestamps are anchored to the suite's frozen
	// clock (FROZEN_DATE), which drifts behind wall-clock time. The retention
	// sweep prunes relative to time.Now(), so without this override the
	// seeded rows disappear once the frozen date is older than the default
	// window. Retention is not what this fixture tests.
	for _, key := range []string{"request_log_retention_days", "request_payload_retention_days"} {
		if err := store.SetConfigValue(ctx, key, "36500"); err != nil {
			return fmt.Errorf("seed retention %s: %w", key, err)
		}
	}

	// Models with capability flags. Policy comes from the capabilities
	// (the derived policy — compat blobs carry only detected facts such as
	// the context window), so no compat blob is seeded here; the routing
	// behavior these fixtures were written against is unchanged.
	models := []storage.Model{
		{
			ID:         "mdl-gpt5",
			ProviderID: "prv-codex",
			Name:       "gpt-5",
			Capabilities: json.RawMessage(`{"streaming":true,"tools":true,"vision":true,` +
				`"web_search":true,"thinking":true}`),
			Priority: 100,
		},
		{
			ID:         "mdl-sonnet",
			ProviderID: "prv-openai",
			Name:       "claude-sonnet-5",
			Capabilities: json.RawMessage(`{"streaming":true,"tools":true,"vision":true,` +
				`"thinking":true}`),
			Priority: 90,
		},
		{
			ID:           "mdl-llama",
			ProviderID:   "prv-ollama",
			Name:         "llama3.3-70b",
			Capabilities: json.RawMessage(`{"streaming":true,"tools":true}`),
			Priority:     50,
		},
		// The test-button target: the Playwright spec clicks
		// THIS model's Test button — the scripted provider below answers
		// deterministically ("OK", fixed reply, no wall-clock data in the
		// badge — latency is not rendered).
		{
			ID:           "mdl-test",
			ProviderID:   "prv-test",
			Name:         "ok-model",
			Capabilities: json.RawMessage(`{"streaming":true,"tools":true,"vision":true}`),
			Priority:     10,
		},
	}
	for _, m := range models {
		if err := store.PutModel(ctx, m); err != nil {
			return fmt.Errorf("seed model %s: %w", m.ID, err)
		}
	}

	// Routing rules (ADR-009): an exact-account chain, a
	// type-entry rule (expands to all accounts of the type at request
	// time), and one with an explicit per-rule strategy override.
	rules := []storage.RoutingRule{
		{
			ID:         "rule-claude",
			MatchModel: "claude-sonnet-5",
			Chain:      []string{"prv-openai/claude-sonnet-5", "prv-ollama/llama3.3-70b"},
			Priority:   100,
			Enabled:    true,
		},
		{
			ID:         "rule-default",
			MatchModel: "*",
			Chain:      []string{"prv-codex/gpt-5"},
			Priority:   10,
			Enabled:    true,
			Strategy:   "fill_first",
		},
	}
	for _, r := range rules {
		if err := store.PutRoutingRule(ctx, r); err != nil {
			return fmt.Errorf("seed rule %s: %w", r.ID, err)
		}
	}

	// Client keys: hash-only storage via the auth package's canonical path
	// would need its CreateClientKey; storage-level rows are equivalent for
	// display (the secret is never stored anyway).
	if err := store.CreateClientKey(ctx, "ckey-claude-code", "Claude Code", "$argon2id$fixture", "pk_1a2b", nil); err != nil {
		return fmt.Errorf("seed client key: %w", err)
	}
	if err := store.CreateClientKey(ctx, "ckey-ci", "CI runner", "$argon2id$fixture", "pk_9f8e", nil); err != nil {
		return fmt.Errorf("seed client key: %w", err)
	}

	// Usage: 14 days of aggregation rows so the Overview chart renders a
	// stable time axis. Anchored to the suite's frozen clock (FROZEN_DATE in
	// webui/e2e/helpers.ts): the SPA renders usage through a 30-day window
	// ending at the page's mocked Date, so a wall-clock "today" would drift
	// out of that window as real time moves past the frozen instant.
	now := time.Date(2026, time.September, 13, 12, 0, 0, 0, time.UTC)
	for i := 13; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format("2006-01-02")
		for _, u := range []storage.UsageDaily{
			{Day: day, ClientKeyID: "ckey-claude-code", ProviderID: "prv-openai", Model: "claude-sonnet-5",
				InputTokens: int64(12000 + i*1000), OutputTokens: int64(3000 + i*200), CacheReadTokens: int64(8000),
				Requests: int64(40 + i*3), Failures: int64(i % 3)},
			{Day: day, ClientKeyID: "ckey-ci", ProviderID: "prv-codex", Model: "gpt-5",
				InputTokens: int64(2000 + i*150), OutputTokens: int64(600 + i*40), Requests: int64(8 + i)},
			{Day: day, ClientKeyID: "ckey-claude-code", ProviderID: "prv-ollama", Model: "glm-5.3-flash",
				InputTokens: int64(900 + i*100), OutputTokens: int64(250 + i*30), Requests: int64(6 + i%4)},
		} {
			if err := store.IncrUsageDaily(ctx, u); err != nil {
				return fmt.Errorf("seed usage %s: %w", day, err)
			}
		}
	}

	// ADR-012 Quota-page cards: live blobs in the uniform window shape (the
	// provider-neutral reading the card renders), plus one account without a
	// blob (the no-live empty state). The blobs are seeded straight into the
	// KV — the fixturesrv never scrapes (the no-live-upstream-calls doctrine).
	sessionPct := 28.8
	weeklyPct := 71.2
	sessionReset := now.Add(4 * time.Hour).Add(59 * time.Minute).Unix()
	weeklyReset := now.Add(5 * time.Hour).Add(11 * time.Minute).Unix()
	if err := store.PutAccountUsage(ctx, "prv-ollama", storage.AccountUsageBlob{
		FetchedAt: now.Unix(),
		Windows: []storage.UsageWindow{
			{Key: "session", Label: "Session", Kind: "percent",
				UsedPct: &sessionPct, RemainingPct: pctPtr(100 - sessionPct),
				ResetAt: sessionReset, Source: "ollama_balance"},
			{Key: "weekly", Label: "Weekly", Kind: "percent",
				UsedPct: &weeklyPct, RemainingPct: pctPtr(100 - weeklyPct),
				ResetAt: weeklyReset, Source: "ollama_balance"},
		},
	}); err != nil {
		return fmt.Errorf("seed ollama usage blob: %w", err)
	}

	// Firecrawl credits (the documented team/credit-usage shape): a live
	// window so the Quota page renders the credit bar and the billing reset
	// alongside the ollama session/weekly windows.
	remainingCredits := 850.0
	planCredits := 1000.0
	creditsReset := now.Add(24 * time.Hour).Unix()
	if err := store.PutAccountUsage(ctx, "prv-firecrawl", storage.AccountUsageBlob{
		FetchedAt: now.Unix(),
		Windows: []storage.UsageWindow{{
			Key: "credits", Label: "Credits", Kind: "credits", Unit: "credits",
			Remaining: &remainingCredits, Limit: &planCredits,
			ResetAt: creditsReset, Source: "firecrawl_credit_usage",
		}},
	}); err != nil {
		return fmt.Errorf("seed firecrawl usage blob: %w", err)
	}

	// Codex header-derived windows + credits: the third provider group on the
	// Quota page, with the window labels the header lengths produce.
	codexPrimary := 12.5
	codexSecondary := 40.0
	codexCredits := 12.5
	if err := store.PutAccountUsage(ctx, "prv-codex", storage.AccountUsageBlob{
		FetchedAt: now.Unix(),
		Windows: []storage.UsageWindow{
			{Key: "codex.primary", Label: "5-hour", Kind: "percent",
				UsedPct: &codexPrimary, RemainingPct: pctPtr(100 - codexPrimary),
				ResetAt: now.Add(2 * time.Hour).Unix(), WindowSeconds: 300 * 60,
				Source: "codex_headers"},
			{Key: "codex.secondary", Label: "Weekly", Kind: "percent",
				UsedPct: &codexSecondary, RemainingPct: pctPtr(100 - codexSecondary),
				ResetAt: now.Add(6 * 24 * time.Hour).Unix(), WindowSeconds: 10080 * 60,
				Source: "codex_headers"},
			{Key: "codex.credits", Label: "Credits", Kind: "credits", Unit: "credits",
				Remaining: &codexCredits, Source: "codex_headers"},
		},
	}); err != nil {
		return fmt.Errorf("seed codex usage blob: %w", err)
	}

	// ADR-010 model-sync state: a deterministic last run, two hours before the
	// frozen clock, so the Models page's summary tiles render derived values —
	// one account that synced, one skipped with a reason (which also covers
	// the long-skip-reason block layout). The sync scheduler is not wired in
	// the fixturesrv, so nothing overwrites this seed.
	if err := store.PutModelSyncState(ctx, storage.ModelSyncState{
		RanAt: now.Add(-2 * time.Hour).Unix(),
		Providers: []storage.ModelSyncProviderState{
			{ProviderID: "prv-ollama", Added: 2, Updated: 1},
			{ProviderID: "prv-codex", Skipped: 1, SkippedReason: "the account answered no model catalog (unsupported endpoint)"},
		},
	}); err != nil {
		return fmt.Errorf("seed model sync state: %w", err)
	}

	// Request logs — deterministic content, relative timestamps. Four rows
	// (Logs-page redesign): a conversation chain (two rows sharing
	// conv_a1b2c3d4 → one gutter line), and a 429→200 healing pair sharing
	// conv_de1a7e00 (chain + healed chip on the 200). Route traces are the
	// real chainTrace v6 shape — the drawer + derivations (REQUESTED,
	// healed) see production-shaped content. No clocks beyond the shared
	// relative-offset pattern.
	base := now.Add(-2 * time.Hour).Unix()
	logs := []storage.RequestLog{
		{
			Timestamp: base, ClientKeyID: "ckey-claude-code", ProviderID: "prv-openai",
			// The client-typed name is the alias; the trace's first event is
			// the alias hop to the configured target (the log row renders it
			// inline, the drawer under Model).
			Model: "claude-sonnet-4-6", Status: 200, LatencyMS: 842,
			Usage: json.RawMessage(`{"input_tokens":1204,"output_tokens":318,"cache_read_input_tokens":512}`),
			// The emulated_tool detail carries a token-shaped value on
			// purpose: the child row must render it masked, so the e2e
			// suite proves the redaction end-to-end.
			RouteTrace:     json.RawMessage(`{"version":8,"events":[{"type":"alias","from":"claude-sonnet-4-6","to":"claude-sonnet-5"},{"type":"model_resolved","from":"claude-sonnet-5","to":"claude-sonnet-5","provider_id":"prv-openai"},{"type":"attempt","provider_id":"prv-openai","model":"claude-sonnet-5"},{"type":"emulated_tool_attempt","provider_id":"prv-firecrawl","to":"web_search","reason":"failed"},{"type":"emulated_tool","provider_id":"prv-firecrawl","to":"web_search","latency_ms":640,"reason":"error emulator_unavailable: emulator search failed: firecrawl: HTTP 401: unauthorized key sk-live-e2efixture1234"}]}`),
			ConversationID: "conv_a1b2c3d4", ConvKey: "sess:11223344-5566-7788-99aa-bbccddeeff00",
			Protocol: "anthropic", Features: json.RawMessage(`{"streaming":true,"tools":true,"thinking":false,"web_search":false,"web_fetch":false,"vision":false}`),
		},
		{
			// Second turn of the same conversation → chain line in the gutter.
			Timestamp: base - 300, ClientKeyID: "ckey-claude-code", ProviderID: "prv-ollama",
			Model: "llama3.3-70b", Status: 200, LatencyMS: 1930,
			Usage:          json.RawMessage(`{"input_tokens":1204,"output_tokens":502}`),
			RouteTrace:     json.RawMessage(`{"version":8,"events":[{"type":"model_resolved","from":"llama3.3-70b","to":"llama3.3-70b","provider_id":"prv-ollama"},{"type":"attempt","provider_id":"prv-openai","model":"claude-sonnet-5"},{"type":"failover","from":"prv-openai","to":"prv-ollama","reason":"upstream 503"},{"type":"attempt","provider_id":"prv-ollama","model":"llama3.3-70b"},{"type":"compat_policy","policy":"thinking_handling","applied":"map-to-reasoning-effort"}]}`),
			ConversationID: "conv_a1b2c3d4", ConvKey: "sess:11223344-5566-7788-99aa-bbccddeeff00",
			Protocol: "anthropic", Features: json.RawMessage(`{"streaming":true,"tools":true,"thinking":true,"web_search":false,"web_fetch":false,"vision":false}`),
		},
		{
			// The failure leg of the healing pair.
			Timestamp: base - 900, ClientKeyID: "ckey-ci", ProviderID: "prv-codex",
			Model: "gpt-5", Status: 429, LatencyMS: 210,
			Usage:          json.RawMessage(`{}`),
			RouteTrace:     json.RawMessage(`{"version":8,"events":[{"type":"model_resolved","from":"gpt-5","to":"gpt-5","provider_id":"prv-codex"},{"type":"failed","class":"rate_limit","http_status":429}]}`),
			ErrorRedacted:  "upstream rate limit exceeded",
			ConversationID: "conv_de1a7e00", ConvKey: "sys:ci-smoke",
			Protocol: "openai", Features: json.RawMessage(`{"streaming":false,"tools":false,"thinking":false,"web_search":false,"web_fetch":false,"vision":false}`),
		},
		{
			// The healed leg: same conversation, succeeded after the 429 —
			// the cross-row heal chip renders (previous failed, this 2xx).
			Timestamp: base - 895, ClientKeyID: "ckey-ci", ProviderID: "prv-ollama",
			Model: "glm-5.3-flash", Status: 200, LatencyMS: 1180,
			Usage: json.RawMessage(`{"input_tokens":88211,"output_tokens":72,"cache_read_input_tokens":88128}`),
			// The vision fallback (ADR-014) in the order production records it:
			// the chain fails on the image, a vision model describes it, the
			// capability fallback is consulted, and the chain is retried with
			// the text in place of the image. The rescue records TWO events
			// (the caption and the consultation) but renders ONE row: the
			// caption subsumes the consultation, which only becomes a row of
			// its own when no model could describe the image.
			RouteTrace:     json.RawMessage(`{"version":8,"events":[{"type":"model_resolved","from":"glm-5.3-flash","to":"ollama-cloud/glm-5.3-flash","provider_id":"prv-ollama"},{"type":"attempt","provider_id":"prv-codex","model":"gpt-5"},{"type":"failed","provider_id":"prv-codex","class":"capability_gap","error_code":"unsupported_image","http_status":400,"failure_position":"pre_stream","capability":"vision","latency_ms":140},{"type":"image_caption","provider_id":"prv-ollama","model":"glm-5.3-vl","latency_ms":820,"usage":{"input_tokens":1180,"output_tokens":46,"cache_read_input_tokens":0},"reason":"184 character(s) described"},{"type":"capability_fallback","capability":"vision","reason":"chain exhausted on capability gaps; described 1 image(s) and retrying the chain with the text in place of the image"},{"type":"failover","from":"prv-codex","to":"prv-ollama","reason":"capability fallback model"},{"type":"attempt","provider_id":"prv-ollama","model":"glm-5.3-flash"}]}`),
			ConversationID: "conv_de1a7e00", ConvKey: "sys:ci-smoke",
			Protocol: "anthropic", Features: json.RawMessage(`{"streaming":false,"tools":false,"thinking":false,"web_search":false,"web_fetch":false,"vision":false}`),
		},
		{
			// The next turn of a conversation that already carried the image:
			// the client re-sent its transcript, the description was already
			// known, and the image was replaced before the dispatch. The trace
			// records the substitution; the log records no step for it, because
			// no request went out — a cached description is the absence of an
			// operation, not an operation that cost nothing.
			Timestamp: base + 120, ClientKeyID: "ckey-claude-code", ProviderID: "prv-ollama",
			Model: "glm-5.3-flash", Status: 200, LatencyMS: 940,
			Usage:          json.RawMessage(`{"input_tokens":88320,"output_tokens":58,"cache_read_input_tokens":0}`),
			RouteTrace:     json.RawMessage(`{"version":8,"events":[{"type":"model_resolved","from":"glm-5.3-flash","to":"ollama-cloud/glm-5.3-flash","provider_id":"prv-ollama"},{"type":"image_caption","provider_id":"prv-ollama","model":"glm-5.3-vl","cache_hit":true,"reason":"184 character(s) reused from the caption cache"},{"type":"capability_fallback","capability":"vision","reason":"chain exhausted on capability gaps; reused 1 cached description(s) and retrying the chain with the text in place of the image"},{"type":"attempt","provider_id":"prv-ollama","model":"glm-5.3-flash"}]}`),
			ConversationID: "conv_ca9e0f21", ConvKey: "sys:caption-cache",
			Protocol: "anthropic", Features: json.RawMessage(`{"streaming":true,"tools":true,"thinking":false,"web_search":false,"web_fetch":false,"vision":true}`),
		},
	}
	for _, l := range logs {
		id, err := store.InsertRequestLog(ctx, l)
		if err != nil {
			return fmt.Errorf("seed request log: %w", err)
		}
		// Sub-operations: the rows whose traces carry a failover
		// / capability-fallback / emulated-tool event get their child rows by
		// the same derivation the server uses, so the fixture exercises the
		// real parent→sub-op rendering (nested table rows + drawer list).
		//
		// Each row also gets its own payload, and the caption row
		// its excerpt instead of a character count — both through the
		// production renderer, so the drawer the baselines capture is
		// production-shaped rather than a hand-written approximation.
		ops := fixtureChildren(l.RouteTrace)
		seeded := make([]routing.ChildPayload, len(ops))
		for i, op := range ops {
			p, ok := fixturePayload(op)
			if !ok {
				continue
			}
			seeded[i] = p
			ops[i] = httpapi.ChildOpWithPayload(op, p)
		}
		ids, err := store.InsertChildLogs(ctx, id, ops)
		if err != nil {
			return fmt.Errorf("seed child logs: %w", err)
		}
		for i, p := range seeded {
			if i >= len(ids) || p.Kind == "" {
				continue
			}
			req, resp, ok := httpapi.RenderChildPayload(p)
			if !ok {
				continue
			}
			if err := store.PutRequestPayload(ctx, storage.RequestPayload{
				OwnerKind:      storage.PayloadOwnerChild,
				OwnerID:        ids[i],
				TS:             ops[i].TS,
				ClientRequest:  req,
				ClientResponse: resp,
			}); err != nil {
				return fmt.Errorf("seed child payload: %w", err)
			}
		}
	}

	// Settings: a few KV overrides so the settings page lists real entries.
	for k, v := range map[string]string{
		"anthropic_surface_non_claude":  "allow",
		"log_retention_days":            "30",
		"request_rate_limit_per_minute": "600",
	} {
		if err := store.SetConfigValue(ctx, k, v); err != nil {
			return fmt.Errorf("seed setting %s: %w", k, err)
		}
	}

	// Seeded runs are configured with an interrupted wizard: every step is
	// marked complete, but it was neither finished nor dismissed, so /setup
	// stays reachable for its screenshots. The empty spec (-seed=false)
	// leaves the entry absent, which is the first-run state the wizard's
	// empty spec covers.
	if err := store.PutOnboardingState(ctx, storage.OnboardingState{
		Version:   storage.OnboardingStateVersion,
		Completed: []string{"provider", "web_tools", "fallbacks", "routing", "key", "done"},
	}); err != nil {
		return fmt.Errorf("seed onboarding state: %w", err)
	}

	return nil
}

// fixtureChildren derives a seeded row's sub-operations with the server's
// own derivation (httpapi.ChildOpsFromTrace), so the fixture's
// parent→sub-op content — including the redaction the real write path
// applies — is production-shaped rather than a hand-written approximation
// that could drift from it.
// fixtureChildren derives a seeded row's sub-operations with the server's
// own derivation (httpapi.ChildOpsFromTrace), so the fixture's
// parent→sub-op content — including the redaction the real write path
// applies — is production-shaped rather than a hand-written approximation
// that could drift from it. Seeded rows have no latency or event offsets:
// the write-time fallback is the production shape for a v9 row.
func fixtureChildren(trace json.RawMessage) []storage.ChildLog {
	return httpapi.ChildOpsFromTrace(trace, time.Now().Unix(), 0)
}

// fixturePayload synthesizes the body a seeded child row shows, so the
// drawer the baselines capture is not an empty state. Fixed text only: the
// fixture server never makes a live call and never reads the clock for
// content. The SHAPE comes from the production renderer
// (httpapi.RenderChildPayload), only the facts are the fixture's own.
func fixturePayload(op storage.ChildLog) (routing.ChildPayload, bool) {
	switch routing.OpKind(op.Kind) {
	case routing.OpEmulatedTool:
		switch op.ToRef {
		case "web_search":
			return routing.ChildPayload{
				Kind: routing.OpEmulatedTool, Tool: "web_search",
				Input: `{"query":"postgres jsonb index"}`,
				Output: `{"query":"postgres jsonb index","results":[` +
					`{"url":"https://www.postgresql.org/docs/current/datatype-json.html","title":"JSON Types","description":"jsonb stores parsed JSON and supports GIN indexes."},` +
					`{"url":"https://www.postgresql.org/docs/current/transaction-iso.html","title":"Transaction Isolation","description":"PostgreSQL implements MVCC isolation levels."}]}`,
			}, true
		case "web_fetch":
			return routing.ChildPayload{
				Kind: routing.OpEmulatedTool, Tool: "web_fetch",
				Input:  `{"url":"https://www.postgresql.org/docs/current/datatype-json.html"}`,
				Output: `{"url":"https://www.postgresql.org/docs/current/datatype-json.html","content":"The jsonb type stores JSON in a decomposed binary format and supports GIN indexes."}`,
			}, true
		}
	case routing.OpImageCaption:
		return routing.ChildPayload{
			Kind:       routing.OpImageCaption,
			ProviderID: op.ProviderID,
			Model:      op.Model,
			Input:      "Describe this image concisely in 2-3 sentences. Focus on the most relevant visual details. The user asked: \"why does this test fail?\"",
			MediaType:  "image/png",
			ImageBytes: 48213,
			Output: "A terminal window showing a failing Go test: the line `TestResolveChain` reports " +
				"`provider not registered`, with the assertion diff printed below the command. " +
				"The error text points at a mock fixture rather than production code.",
		}, true
	}
	// A failover names its reason and nothing else: no body, and the row keeps
	// the trace's detail.
	return routing.ChildPayload{}, false
}
