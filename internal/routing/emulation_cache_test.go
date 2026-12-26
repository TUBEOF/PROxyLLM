package routing_test

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/tubeof/proxyllm/internal/cache"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// Web-tool results cross turn boundaries as the client's history. The client
// wire carries the search excerpt nowhere and the fetched page only as
// address, title and date; the proxy's cache is what lets a later turn see
// the content again. These tests run against the real Redis the cache uses —
// the key, TTL and eviction behavior are exactly what is under test.

// newRoutingCache returns a cache on the shared test Redis plus a client-key
// scope unique to this test. Only that scope's keys are removed at the end.
func newRoutingCache(t *testing.T) (*cache.Cache, string) {
	t.Helper()
	url := os.Getenv("REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:6379/0"
	}
	c, err := cache.New(url, nil)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	clientKeyID := "routing-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Get(ctx, clientKeyID, "probe"); err != nil {
		t.Fatalf("Redis (REDIS_URL or the local default) is not reachable: %v", err)
	}
	t.Cleanup(func() {
		deleteCacheScope(t, url, clientKeyID)
		_ = c.Close()
	})
	return c, clientKeyID
}

// deleteCacheScope removes only the keys under one client-key prefix.
func deleteCacheScope(t *testing.T, redisURL, clientKeyID string) {
	t.Helper()
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Logf("cleanup: %v", err)
		return
	}
	rdb := redis.NewClient(opts)
	defer func() { _ = rdb.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for key := range rdb.Scan(ctx, 0, cache.Key(clientKeyID, "*"), 100).Iterator().Vals(ctx) {
		if err := rdb.Del(ctx, key).Err(); err != nil {
			t.Logf("cleanup: del %s: %v", key, err)
		}
	}
}

// historyStreamProvider answers every round with plain text and records the
// request the upstream received.
type historyStreamProvider struct {
	lastReq ir.Request
}

func (p *historyStreamProvider) ID() string { return "hist" }
func (p *historyStreamProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *historyStreamProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *historyStreamProvider) Complete(_ context.Context, req ir.Request) (ir.Response, error) {
	p.lastReq = req
	return ir.Response{ID: "h1", StopReason: ir.StopEndTurn,
		Content: []ir.Part{ir.TextPart{Text: "done"}}}, nil
}

func (p *historyStreamProvider) Stream(_ context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.lastReq = req
	return responseStream(ir.Response{ID: "h1", StopReason: ir.StopEndTurn,
		Content: []ir.Part{ir.TextPart{Text: "done"}}}), func() {}, nil
}

// historyFetchPart returns the web_fetch result part a dispatch carried.
func historyFetchPart(req ir.Request) (ir.ServerToolResultPart, bool) {
	for _, msg := range req.Messages {
		for _, part := range msg.Parts {
			if r, ok := part.(ir.ServerToolResultPart); ok && r.ToolName == "web_fetch" {
				return r, true
			}
		}
	}
	return ir.ServerToolResultPart{}, false
}

const (
	historyPageURL  = "https://example.com/article"
	historyPageBody = "The full article body the client never sends back."
	historyToolID   = "tc2" // the call ID emulFetchProvider issues
)

// historyFetchRequest is the follow-up turn: the client sends the previous
// web_fetch result back the way its wire carries it — address, title and
// date, no page content.
func historyFetchRequest() ir.Request {
	return ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Name: "web_fetch", ServerTool: &ir.ServerToolConfig{MaxUses: 10}, Emulated: true}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "read " + historyPageURL + " please"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				ir.ServerToolUsePart{ID: historyToolID, Name: "web_fetch",
					Input: []byte(`{"url":"` + historyPageURL + `"}`)},
				ir.ServerToolResultPart{ToolUseID: historyToolID, ToolName: "web_fetch",
					Fetch: &ir.WebFetchContent{URL: historyPageURL, Title: "Article Title",
						RetrievedAt: "2026-12-01T00:00:00Z"}},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "summarize the page"}}},
		},
	}
}

// TestExecuteStream_HistoryRestoresPageExcerpt: a web_fetch answered in an
// earlier turn is cached in full; when the client sends the result block back
// without its page content, the dispatch to the upstream carries the cached
// content again. Without a cache — REDIS_URL unset or Redis down — the
// history rides as the client sent it and the model sees the address, title
// and date only.
func TestExecuteStream_HistoryRestoresPageExcerpt(t *testing.T) {
	c, clientKeyID := newRoutingCache(t)
	ctx := routing.WithClientKeyID(context.Background(), clientKeyID)

	// Turn 1: the proxy answers a web_fetch call and caches the full result.
	seed := &emulFetchProvider{}
	seedEmu := &fakeEmulator{fetchAnswers: []string{`{"URL":"` + historyPageURL +
		`","Title":"Article Title","Source":"text","MediaType":"text/plain","Data":"` +
		historyPageBody + `","CitationsEnabled":false,"RetrievedAt":"2025-08-25T10:30:00Z"}`}}
	seedExec := routing.NewExecutor(routing.ExecutorConfig{
		Registry: regOf(seed),
		Health:   routing.NewHealthTracker(),
		Emulator: seedEmu,
		Cache:    c,
	})
	seedReq := ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Name: "web_fetch", ServerTool: &ir.ServerToolConfig{MaxUses: 10}, Emulated: true}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "read " + historyPageURL + " please"}}},
		},
	}
	if _, _, err := seedExec.Execute(ctx, []routing.ChainEntry{{ProviderID: "emulfetch"}}, seedReq); err != nil {
		t.Fatalf("seed Execute: %v", err)
	}

	payload, found, err := c.Get(context.Background(), clientKeyID, historyToolID)
	if err != nil || !found {
		t.Fatalf("the answered call was not cached: found=%v err=%v", found, err)
	}
	var cached ir.ServerToolResultPart
	if err := json.Unmarshal(payload, &cached); err != nil {
		t.Fatalf("cached payload: %v", err)
	}
	if cached.Fetch == nil || cached.Fetch.Data != historyPageBody {
		t.Fatalf("cached fetch = %+v, want the full page body", cached.Fetch)
	}

	// Turn 2: the history goes back to the upstream with the cached page.
	t.Run("history carries the cached page", func(t *testing.T) {
		p := &historyStreamProvider{}
		exec := routing.NewExecutor(routing.ExecutorConfig{
			Registry: regOf(p),
			Health:   routing.NewHealthTracker(),
			Cache:    c,
		})
		ch, cancel, _, err := exec.ExecuteStream(ctx, []routing.ChainEntry{{ProviderID: "hist"}}, historyFetchRequest())
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		defer cancel()
		_ = drainStream(t, ch)

		got, ok := historyFetchPart(p.lastReq)
		if !ok {
			t.Fatalf("upstream request lost the web_fetch history part: %+v", p.lastReq.Messages)
		}
		if got.Fetch == nil || got.Fetch.Data != historyPageBody {
			t.Errorf("upstream page content = %+v, want the cached body %q", got.Fetch, historyPageBody)
		}
		if got.Fetch != nil && (got.Fetch.URL != historyPageURL || got.Fetch.Title != "Article Title") {
			t.Errorf("upstream url/title = %q/%q, want the cached page's", got.Fetch.URL, got.Fetch.Title)
		}
	})

	t.Run("without a cache the history rides as sent", func(t *testing.T) {
		p := &historyStreamProvider{}
		exec := routing.NewExecutor(routing.ExecutorConfig{
			Registry: regOf(p),
			Health:   routing.NewHealthTracker(),
		})
		ch, cancel, _, err := exec.ExecuteStream(ctx, []routing.ChainEntry{{ProviderID: "hist"}}, historyFetchRequest())
		if err != nil {
			t.Fatalf("ExecuteStream: %v", err)
		}
		defer cancel()
		_ = drainStream(t, ch)

		got, ok := historyFetchPart(p.lastReq)
		if !ok {
			t.Fatalf("upstream request lost the web_fetch history part: %+v", p.lastReq.Messages)
		}
		if got.Fetch == nil || got.Fetch.Data != "" {
			t.Errorf("page content = %+v, want none (there is no cache to restore from)", got.Fetch)
		}
		if got.Fetch.Title != "Article Title" || got.Fetch.RetrievedAt != "2026-12-01T00:00:00Z" {
			t.Errorf("client-carried title/date = %q/%q, want them untouched",
				got.Fetch.Title, got.Fetch.RetrievedAt)
		}
	})

	t.Run("an unreachable redis serves the history as sent", func(t *testing.T) {
		dead, err := cache.New("redis://127.0.0.1:1/0", nil)
		if err != nil {
			t.Fatalf("cache.New: %v", err)
		}
		defer func() { _ = dead.Close() }()

		p := &historyStreamProvider{}
		exec := routing.NewExecutor(routing.ExecutorConfig{
			Registry: regOf(p),
			Health:   routing.NewHealthTracker(),
			Cache:    dead,
		})
		ch, cancel, _, err := exec.ExecuteStream(ctx, []routing.ChainEntry{{ProviderID: "hist"}}, historyFetchRequest())
		if err != nil {
			t.Fatalf("ExecuteStream must survive a Redis outage: %v", err)
		}
		defer cancel()
		_ = drainStream(t, ch)

		got, ok := historyFetchPart(p.lastReq)
		if !ok {
			t.Fatalf("upstream request lost the web_fetch history part: %+v", p.lastReq.Messages)
		}
		if got.Fetch == nil || got.Fetch.Data != "" {
			t.Errorf("page content = %+v, want none (the cache is down)", got.Fetch)
		}
	})
}
