// The Firecrawl usage probe resolves the account's base_url the same way
// construction does (webui.MergeProviderConfig: the account's own config
// WINS over the type settings) — a base_url set in the TYPE settings (the
// catalog's only field for it) must reach the probe, or the account's API
// key goes to the public firecrawl.dev host and the card shows the probe
// error in place of its last good reading.
package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/server/webui"
	"github.com/tubeof/proxyllm/internal/storage"
)

func TestFirecrawlUsageProbe_UsesTheTypeSettingsBaseURL(t *testing.T) {
	var hits int64
	fc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"remainingCredits":42,"planCredits":100}}`))
	}))
	defer fc.Close()

	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ekey := make([]byte, 32)
	if e, err := storage.NewEnvelope(ekey); err != nil {
		t.Fatal(err)
	} else {
		st.SetEnvelope(e)
	}
	ctx := context.Background()
	if err := st.EnsureProvider(ctx, "acc-fc", "firecrawl", "Crawler"); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProviderTokens(ctx, storage.ProviderToken{ProviderID: "acc-fc",
		Kind: "access_token", Secret: []byte("fc-key")}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProviderTypeSettings(ctx, map[string]json.RawMessage{
		"firecrawl": json.RawMessage(`{"base_url":"` + fc.URL + `"}`),
	}); err != nil {
		t.Fatal(err)
	}

	p := s_probeForTest(t, st)
	out := p(ctx, "acc-fc", st)
	if !out.OK {
		t.Fatalf("refresh: %+v", out)
	}
	if atomic.LoadInt64(&hits) == 0 {
		t.Fatal("the probe went to the hosted default, not the configured base_url")
	}
	blob, ok, err := st.GetAccountUsage(ctx, "acc-fc")
	if err != nil || !ok {
		t.Fatalf("usage blob: ok=%v err=%v", ok, err)
	}
	if blob.Error != "" {
		t.Fatalf("probe recorded an error: %s", blob.Error)
	}
}

// The test drives the PRODUCTION closure (prodUsageProber), not a rebuilt
// one — the fixed-host ollama prober stays unused for a firecrawl account.
func s_probeForTest(t *testing.T, st *storage.Store) func(ctx context.Context, accountID string, store *storage.Store) webui.RefreshOutcome {
	t.Helper()
	return (&Server{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).prodUsageProber()
}
