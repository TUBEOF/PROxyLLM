package storage

// ADR-012: account_usage KV round-trip.

import (
	"context"
	"testing"
)

func TestAccountUsageBlob_RoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Missing key: ok=false, zero blob, no error (the never-scraped state).
	if _, ok, err := st.GetAccountUsage(ctx, "acct-a"); err != nil || ok {
		t.Fatalf("missing: ok=%v err=%v, want false/nil", ok, err)
	}

	remaining := 42.5
	want := AccountUsageBlob{
		FetchedAt: 1_790_000_000,
		Windows: []UsageWindow{
			{Key: "session", Label: "Session", Kind: "percent",
				RemainingPct: &remaining, ResetAt: 1_790_010_000, Source: "ollama_balance"},
		},
	}
	if err := st.PutAccountUsage(ctx, "acct-a", want); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, ok, err := st.GetAccountUsage(ctx, "acct-a")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.FetchedAt != want.FetchedAt || len(got.Windows) != 1 ||
		got.Windows[0].Key != "session" || got.Windows[0].RemainingPct == nil ||
		*got.Windows[0].RemainingPct != remaining || got.Windows[0].ResetAt != 1_790_010_000 {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	// HasWindows is the "is there anything to draw" test: a blob with a
	// window draws, an error-only blob (the failed-scrape shape) does not —
	// the card renders the error instead of a pair of empty bars.
	if !got.HasWindows() {
		t.Error("a blob with session+weekly windows must report HasWindows")
	}
	if (AccountUsageBlob{Error: "HTTP 403"}).HasWindows() {
		t.Error("an error-only blob must not report HasWindows")
	}
	if (AccountUsageBlob{}).HasWindows() {
		t.Error("a zero blob must not report HasWindows")
	}

	// Corrupted blob degrades to ok=false (never an error).
	if err := st.SetConfigValue(ctx, accountUsageKey("acct-b"), "{not json"); err != nil {
		t.Fatalf("seed corrupt: %v", err)
	}
	if _, ok, err := st.GetAccountUsage(ctx, "acct-b"); err != nil || ok {
		t.Fatalf("corrupted: ok=%v err=%v, want false/nil", ok, err)
	}
}

// The uniform windows[] list is the only usage shape. Remaining percent is
// the UI-facing reading, used percent is the source-native one.
func TestAccountUsageBlob_WindowsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	remaining := 71.2
	used := 28.8
	credits := 850.0
	limit := 1000.0
	blob := AccountUsageBlob{
		FetchedAt: 1_790_000_000,
		Windows: []UsageWindow{
			{Key: "session", Label: "Session", Kind: "percent",
				RemainingPct: &remaining, UsedPct: &used, ResetAt: 1_790_010_000,
				Source: "ollama_balance"},
			{Key: "credits", Label: "Credits", Kind: "credits", Unit: "credits",
				Remaining: &credits, Limit: &limit, ResetAt: 1_790_020_000,
				Source: "firecrawl_credit_usage"},
		},
	}
	if err := st.PutAccountUsage(ctx, "acct-a", blob); err != nil {
		t.Fatalf("put: %v", err)
	}
	got, ok, err := st.GetAccountUsage(ctx, "acct-a")
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if got.SchemaVersion != AccountUsageSchemaVersion {
		t.Errorf("schema = %d, want %d", got.SchemaVersion, AccountUsageSchemaVersion)
	}
	if len(got.Windows) != 2 || got.Windows[0].RemainingPct == nil ||
		*got.Windows[0].RemainingPct != remaining {
		t.Errorf("windows = %+v, want the two stored entries", got.Windows)
	}
	if got.Windows[1].Remaining == nil || *got.Windows[1].Remaining != credits ||
		got.Windows[1].Limit == nil || *got.Windows[1].Limit != limit {
		t.Errorf("credits window = %+v, want %v/%v", got.Windows[1], credits, limit)
	}
}
