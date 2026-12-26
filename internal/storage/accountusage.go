package storage

// ADR-012 — per-account usage snapshot (the Quota page's cached backend).
// The latest scrape result per account rides the config-KV under the
// `account_usage:<providerID>` namespace: one JSON blob, written by the
// usage prober after a live scrape and read by the admin API + WebUI. No new
// migration — the config table is the typed-free top layer; the typed shape
// lives here.

import (
	"context"
	"encoding/json"
	"fmt"
)

// AccountUsageSchemaVersion is the current blob schema: the uniform
// windows[] list is the only usage shape.
const AccountUsageSchemaVersion = 2

// UsageWindow is one limit window in the provider-neutral shape the Quota
// card renders. Percent fields are 0–100; RemainingPct is the UI-facing
// reading (the bar shows remaining), UsedPct is the source-native figure.
// ResetAt is unix seconds (0 = unknown).
type UsageWindow struct {
	Key           string   `json:"key"`                     // session, weekly, monthly, credits, codex.primary, ...
	Label         string   `json:"label,omitempty"`         // display label
	Kind          string   `json:"kind,omitempty"`          // percent | credits | usd
	RemainingPct  *float64 `json:"remaining_pct,omitempty"` // 0..100
	UsedPct       *float64 `json:"used_pct,omitempty"`      // source-native used percent
	Remaining     *float64 `json:"remaining,omitempty"`
	Limit         *float64 `json:"limit,omitempty"`
	Unit          string   `json:"unit,omitempty"` // credits | usd | requests
	Unlimited     bool     `json:"unlimited,omitempty"`
	ResetAt       int64    `json:"reset_at,omitempty"`       // unix seconds
	WindowSeconds int64    `json:"window_seconds,omitempty"` // 0 = unknown
	Source        string   `json:"source,omitempty"`         // ollama_balance | ollama_settings | firecrawl_credit_usage | codex_headers | codex_sse
	Note          string   `json:"note,omitempty"`           // non-numeric balance, plan notes
}

// AccountUsageBlob is one account's last-known usage/limit state: the
// uniform windows list is the only shape it carries.
type AccountUsageBlob struct {
	SchemaVersion int           `json:"schema_version,omitempty"`
	FetchedAt     int64         `json:"fetched_at,omitempty"` // unix seconds; 0 = never fetched
	Error         string        `json:"error,omitempty"`      // last scrape error ("" = none)
	Windows       []UsageWindow `json:"windows,omitempty"`
}

// Normalize stamps the schema version. It is called on every read and
// write, so a stored blob always reads as its current schema.
func (b *AccountUsageBlob) Normalize() {
	if b.SchemaVersion == 0 {
		b.SchemaVersion = AccountUsageSchemaVersion
	}
}

// HasWindows reports whether the blob carries at least one live window —
// the honest "is there anything to draw" test. An error-only blob (a failed
// scrape persists Error and nothing else) has none, and the card renders
// that error instead of a pair of empty bars.
func (b AccountUsageBlob) HasWindows() bool {
	return len(b.Windows) > 0
}

// accountUsageKey is the config-KV key for one account's usage blob.
func accountUsageKey(providerID string) string {
	return "account_usage:" + providerID
}

// PutAccountUsage persists one account's usage blob. The blob was already
// shaped by the prober; encoding failures are storage-internal and surface.
func (s *Store) PutAccountUsage(ctx context.Context, providerID string, b AccountUsageBlob) error {
	b.Normalize()
	raw, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("storage: encode account usage: %w", err)
	}
	return s.SetConfigValue(ctx, accountUsageKey(providerID), string(raw))
}

// GetAccountUsage reads one account's usage blob. Missing key → ok=false
// (the normal never-scraped state); corrupted blobs degrade to ok=false
// with a discarded payload (readers must never de-route on store noise —
// the fallbackList contract).
func (s *Store) GetAccountUsage(ctx context.Context, providerID string) (AccountUsageBlob, bool, error) {
	v, ok, err := s.GetConfigValue(ctx, accountUsageKey(providerID))
	if err != nil || !ok {
		return AccountUsageBlob{}, false, err
	}
	var b AccountUsageBlob
	if err := json.Unmarshal([]byte(v), &b); err != nil {
		return AccountUsageBlob{}, false, nil
	}
	b.Normalize()
	return b, true, nil
}
