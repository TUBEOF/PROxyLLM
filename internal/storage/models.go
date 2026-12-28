package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Model is one persisted model row: the
// per-model compatibility policy lives in Compat JSON, a per-field override
// of the policy the server derives from the capabilities.
type Model struct {
	ID           string
	ProviderID   string
	Name         string
	Capabilities json.RawMessage
	Compat       json.RawMessage
	Priority     int
	// Origin is where the row came from (ADR-010): "manual" (operator-
	// created; the sync never touches or deletes it) or "synced"
	// (imported/updated by the model-sync run). The empty value reads as
	// "manual" at the write boundary — the operator's save sets it.
	Origin string
}

// model origins (models.origin column values).
const (
	// ModelOriginManual is the operator-curated origin; the model-sync
	// never updates or deletes these rows.
	ModelManualOrigin = "manual"
	// ModelSyncedOrigin marks rows the model-sync imported; the sync
	// updates their names and deletes them when the upstream drops them.
	ModelSyncedOrigin = "synced"
)

// pinned capabilities: the capabilities blob's "pinned" object marks
// operator overrides; learning (MergeLearnedCapability) never touches them.

// PutModel upserts one model. The provider must exist — the FK is the
// referential guarantee that model rows never dangle behind a deleted
// provider. The origin persists as given: the operator's WebUI save keeps
// "manual" (the default), the sync writes "synced" — one upsert path, the
// caller owns the lifecycle semantics.
func (s *Store) PutModel(ctx context.Context, m Model) error {
	if m.ID == "" {
		return fmt.Errorf("model without id: %w", ErrInvalid)
	}
	if m.ProviderID == "" {
		return fmt.Errorf("model %s: missing provider_id: %w", m.ID, ErrInvalid)
	}
	if len(m.Capabilities) == 0 {
		m.Capabilities = json.RawMessage("{}")
	}
	if len(m.Compat) == 0 {
		m.Compat = json.RawMessage("{}")
	}
	if err := rejectCompatPolicyKeys(m.Compat); err != nil {
		return err
	}
	if m.Origin == "" {
		m.Origin = ModelManualOrigin
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO models (id, provider_id, name, capabilities, compat, priority, origin)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT(id) DO UPDATE SET
			provider_id   = excluded.provider_id,
			name          = excluded.name,
			capabilities  = excluded.capabilities,
			compat        = excluded.compat,
			priority      = excluded.priority,
			origin        = excluded.origin`,
		m.ID, m.ProviderID, m.Name, string(m.Capabilities), string(m.Compat), m.Priority, m.Origin)
	return err
}

// GetModel loads one model by ID. Missing rows are ErrNotFound.
func (s *Store) GetModel(ctx context.Context, id string) (Model, error) {
	var m Model
	var caps, compat string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, provider_id, name, capabilities, compat, priority, origin
		FROM models WHERE id = $1`, id).
		Scan(&m.ID, &m.ProviderID, &m.Name, &caps, &compat, &m.Priority, &m.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, fmt.Errorf("storage: model %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Model{}, err
	}
	m.Capabilities = json.RawMessage(caps)
	m.Compat = json.RawMessage(compat)
	return m, nil
}

// ListModels returns every model (the console's Models page list).
func (s *Store) ListModels(ctx context.Context) ([]Model, error) {
	return s.queryModels(ctx, `SELECT id, provider_id, name, capabilities, compat, priority, origin
		FROM models ORDER BY id ASC`)
}

// ListModelsByProvider returns the models of one provider (provider detail
// drawer). Empty result is valid — a provider may have no models yet.
func (s *Store) ListModelsByProvider(ctx context.Context, providerID string) ([]Model, error) {
	return s.queryModels(ctx, `SELECT id, provider_id, name, capabilities, compat, priority, origin
		FROM models WHERE provider_id = $1 ORDER BY id ASC`, providerID)
}

// queryModels is the shared row scanner for the model list surfaces.
func (s *Store) queryModels(ctx context.Context, query string, args ...any) ([]Model, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Model
	for rows.Next() {
		var m Model
		var caps, compat string
		if err := rows.Scan(&m.ID, &m.ProviderID, &m.Name, &caps, &compat, &m.Priority, &m.Origin); err != nil {
			return nil, err
		}
		m.Capabilities = json.RawMessage(caps)
		m.Compat = json.RawMessage(compat)
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteModelsNotIn removes the provider's synced model rows that are not in
// keepIDs (ADR-010 sync policy: upstream-dropped models disappear, operator
// rows and the just-synced set survive). origin must be ModelSyncedOrigin —
// manual rows are never bulk-deleted here; any other value is refused at
// this write boundary so a sync bug cannot wipe the operator's models.
func (s *Store) DeleteModelsNotIn(ctx context.Context, providerID string, keepIDs []string, origin string) error {
	if origin != ModelSyncedOrigin {
		return fmt.Errorf("storage: bulk model delete restricted to %q origin (got %q): %w",
			ModelSyncedOrigin, origin, ErrInvalid)
	}
	if keepIDs == nil {
		keepIDs = []string{}
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM models
		WHERE provider_id = $1 AND origin = $2
		  AND id <> ALL($3::text[])`,
		providerID, origin, keepIDs)
	return err
}

// DeleteModel removes one model. Missing rows are ErrNotFound.
func (s *Store) DeleteModel(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM models WHERE id = $1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("storage: model %s: %w", id, ErrNotFound)
	}
	return nil
}

// rejectCompatPolicyKeys refuses a compat blob that tries to pin a policy
// knob (thinking handling, emulation, cache markers). The compat model
// carries facts about the row — the detected context window and the
// operator-supplied output limit (max_tokens_clamp, a non-negative integer);
// policy comes from the row's capabilities, never from a stored override with
// no writer.
func rejectCompatPolicyKeys(compat json.RawMessage) error {
	var blob map[string]json.RawMessage
	if err := json.Unmarshal(compat, &blob); err != nil {
		return fmt.Errorf("model compat: not a JSON object: %w: %w", ErrInvalid, err)
	}
	for k, raw := range blob {
		switch k {
		case "context_window":
		case "max_tokens_clamp":
			trimmed := bytes.TrimSpace(raw)
			if string(trimmed) == "null" {
				return fmt.Errorf("model compat: max_tokens_clamp must be a non-negative integer, not null: %w", ErrInvalid)
			}
			var v int
			if err := json.Unmarshal(trimmed, &v); err != nil || v < 0 {
				return fmt.Errorf("model compat: max_tokens_clamp must be a non-negative integer: %w", ErrInvalid)
			}
		default:
			return fmt.Errorf("model compat: policy override %q has no writer — policy derives from the row's capabilities: %w", k, ErrInvalid)
		}
	}
	return nil
}

// MaxTokensClampFromCompat extracts a positive max_tokens_clamp from a compat
// blob; missing, malformed or non-positive values read as 0 (off).
func MaxTokensClampFromCompat(compat json.RawMessage) int {
	if len(compat) == 0 {
		return 0
	}
	var blob struct {
		MaxTokensClamp int `json:"max_tokens_clamp"`
	}
	if err := json.Unmarshal(compat, &blob); err != nil || blob.MaxTokensClamp < 0 {
		return 0
	}
	return blob.MaxTokensClamp
}

// ContextWindowFromCompat extracts a non-zero context_window from a compat
// blob; missing or malformed blobs read as 0 (undeclared). Single source for
// the compat blob's context_window key — the model sync's pin check reads it
// through here.
//
// The window is detected and persisted as a fact about the model row. It does
// not gate the vision rescue: the fallback models describe an image rather
// than holding the conversation, so a small window cannot disqualify a
// describer.
func ContextWindowFromCompat(compat json.RawMessage) int {
	if len(compat) == 0 {
		return 0
	}
	var blob struct {
		ContextWindow int `json:"context_window"`
	}
	if err := json.Unmarshal(compat, &blob); err != nil {
		return 0
	}
	return blob.ContextWindow
}

// GetModelByProviderAndName loads one model by its upstream pair (provider
// + wire name). The learning path needs this lookup: a capability_gap fires
// with the chain entry's wire model, while the row is keyed by the prefixed
// routing ID. Missing rows are ErrNotFound.
func (s *Store) GetModelByProviderAndName(ctx context.Context, providerID, name string) (Model, error) {
	var m Model
	var caps, compat string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, provider_id, name, capabilities, compat, priority, origin
		FROM models WHERE provider_id = $1 AND name = $2`, providerID, name).
		Scan(&m.ID, &m.ProviderID, &m.Name, &caps, &compat, &m.Priority, &m.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, fmt.Errorf("storage: model %s/%s: %w", providerID, name, ErrNotFound)
	}
	if err != nil {
		return Model{}, err
	}
	m.Capabilities = json.RawMessage(caps)
	m.Compat = json.RawMessage(compat)
	return m, nil
}

// MergeLearnedCapability writes one learned capability value into the model
// row's capabilities blob (automatic capabilities). The row is
// located by the upstream pair (provider + wire name) — what a real
// upstream rejection knows. A pinned capability (operator override in the
// capabilities blob's "pinned" object) is never overwritten: manual
// selection stops the learning for exactly that flag. The row's origin and
// all other columns are untouched — learning must not flip a synced row to
// manual (the sync would otherwise stop deleting it when upstream drops
// it) and must not race the operator's model save (the read-modify-write
// runs in ONE transaction, so a concurrent PUT /api/admin/models cannot be
// silently reverted by a stale write). Unknown rows are a no-op (models
// can route without a row; learning is opportunistic), any other store
// error is returned.
func (s *Store) MergeLearnedCapability(ctx context.Context, providerID, wireName, capability string, value bool) error {
	// One transaction covers lookup + write: the operator's model editor
	// writes the same row concurrently (PUT /api/admin/models), and a
	// learning goroutine that loaded the row before that write must not
	// overwrite the operator's just-saved capabilities/pinned with stale
	// values.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var caps string
	// FOR UPDATE holds the row against the operator's model save for the
	// duration of the read-modify-write: without it, a concurrent save could
	// commit between this read and the update below and be silently reverted.
	err = tx.QueryRowContext(ctx, `
		SELECT capabilities FROM models WHERE provider_id = $1 AND name = $2 FOR UPDATE`,
		providerID, wireName).Scan(&caps)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // no row to learn into — nothing to do
	}
	if err != nil {
		return err
	}

	// Parse the blob defensively: unknown shapes degrade to a fresh object
	// (the write below re-serializes only the keys we know).
	blob := map[string]any{}
	if len(caps) > 0 {
		if err := json.Unmarshal([]byte(caps), &blob); err != nil || blob == nil {
			// Unmarshal of literal `null` leaves the map nil WITHOUT an
			// error — a stored blob would panic the learning goroutine on
			// the write below. Reset, like any other unknown shape.
			blob = map[string]any{}
		}
	}

	pinned, _ := blob["pinned"].(map[string]any)
	if pinned == nil {
		pinned = map[string]any{}
	}
	if pinned[capability] == true {
		return nil // operator override wins — learning stops for this flag
	}
	blob[capability] = value
	blob["pinned"] = pinned

	raw, err := json.Marshal(blob)
	if err != nil {
		return fmt.Errorf("storage: encode learned capabilities: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE models SET capabilities = $1 WHERE provider_id = $2 AND name = $3`,
		string(raw), providerID, wireName); err != nil {
		return err
	}
	return tx.Commit()
}
