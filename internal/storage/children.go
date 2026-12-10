package storage

import (
	"context"
	"encoding/json"
	"strings"
)

// ChildLog is one persisted sub-operation of a request (Logs page):
// a chain failover, a capability (vision) fallback model walk,
// or an emulated web-tool call. It is derived from the parent request's
// route_trace by routing.ChildOps and stored beside it so the operation is
// visible as its own row (a same-provider retry is deliberately NOT a row
// — it is one attempt of the same operation, and a retry storm would flood
// the log; it stays a timeline event).
//
// It carries provider/model identity and an operator-facing detail string
// only — never request bodies, headers, or credentials. Detail is
// upstream-influenced for the emulation case and is masked by the write
// path (httpapi.ChildOpsFromTrace) before it reaches this table.
type ChildLog struct {
	ID       int64
	ParentID int64
	TS       int64

	// Kind is the routing.OpKind string ("failover", "capability_fallback",
	// "emulated_tool").
	Kind string

	ProviderID string
	Model      string

	// FromRef/ToRef carry a transition's endpoints (provider or account
	// identity for failover, the tool name in ToRef for emulated_tool).
	FromRef string
	ToRef   string

	Detail string

	// LatencyMS is how long the step took, when it was a step that took time
	// (a describer call, an emulated web-tool invocation). Zero for a
	// transition, which is an event rather than an operation.
	LatencyMS int64

	// Usage is the token spend of the step, as the same JSON object
	// request_logs carries. A web-tool call spends tokens on the model's side
	// of the round trip, not here; a describer call spends what the vision
	// model reported. Empty is stored as '{}' so the WebUI reads one shape.
	Usage json.RawMessage
}

// InsertChildLogs appends a request's sub-operation rows, all under one
// parent request-log id, and returns the ids it allocated in insertion order.
// A no-op (no INSERT) when ops is empty, so the common case — a request with
// no failover/emulation/retry — costs nothing.
//
// The ids come back because a sub-operation's own payload is addressed by its
// row id (request_payloads owner_kind "child"): a detail view needs to know
// which row it is showing, and deriving that from a second query would re-read
// what this call already knows.
func (s *Store) InsertChildLogs(ctx context.Context, parentID int64, ops []ChildLog) ([]int64, error) {
	ids := make([]int64, 0, len(ops))
	if len(ops) == 0 {
		return ids, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// RETURNING id (SQLite ≥ 3.35) rather than LastInsertId: one statement per
	// op either way, and the allocated id arrives with the row it belongs to
	// instead of being read back off a shared connection (wrong if anything
	// else wrote in between).
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO request_child_logs (parent_id, ts, kind, provider_id, model, from_ref, to_ref, detail, latency_ms, usage)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()

	for _, op := range ops {
		usage := op.Usage
		if len(usage) == 0 {
			usage = json.RawMessage(`{}`)
		}
		var id int64
		if err := stmt.QueryRowContext(ctx, parentID, op.TS, op.Kind,
			op.ProviderID, op.Model, op.FromRef, op.ToRef, op.Detail,
			op.LatencyMS, string(usage)).Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// ListChildLogsForParents returns each parent's sub-operations, keyed by
// parent id, in insertion order. One query for a whole page of parents —
// never one query per row. An empty parent list issues no query (SQLite has
// no empty IN list), and a parent with no children is simply absent from
// the map.
func (s *Store) ListChildLogsForParents(ctx context.Context, parentIDs []int64) (map[int64][]ChildLog, error) {
	out := map[int64][]ChildLog{}
	if len(parentIDs) == 0 {
		return out, nil
	}

	// Placeholders are generated from the arg count only — no user text
	// enters the SQL string.
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(parentIDs)), ",")
	q := `SELECT id, parent_id, ts, kind, provider_id, model, from_ref, to_ref, detail, latency_ms, usage FROM request_child_logs WHERE parent_id IN (` + placeholders + `) ORDER BY id` //nolint:gosec // placeholders are fixed literals; values stay bound args
	args := make([]any, 0, len(parentIDs))
	for _, id := range parentIDs {
		args = append(args, id)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var c ChildLog
		var providerID, model, fromRef, toRef, detail, usage string
		if err := rows.Scan(&c.ID, &c.ParentID, &c.TS, &c.Kind, &providerID,
			&model, &fromRef, &toRef, &detail, &c.LatencyMS, &usage); err != nil {
			return nil, err
		}
		c.ProviderID, c.Model = providerID, model
		c.FromRef, c.ToRef, c.Detail = fromRef, toRef, detail
		c.Usage = json.RawMessage(usage)
		out[c.ParentID] = append(out[c.ParentID], c)
	}
	return out, rows.Err()
}

// WebToolCount is one account's emulated web-tool call tally: OK counts the
// calls whose row detail reports an answer, Failed the ones whose detail
// begins with the failed-call contract ("error …").
type WebToolCount struct {
	OK     int64
	Failed int64
}

// WebToolCallCounts aggregates the emulated web-tool rows per account
// (the Quota card's calls line). Rows are grouped by their stored account;
// a row the write path could not attribute keeps the empty account and is
// returned under "" — the caller decides how a headless row renders, the
// data layer never drops it.
func (s *Store) WebToolCallCounts(ctx context.Context) (map[string]WebToolCount, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT COALESCE(provider_id, ''),
		        CASE WHEN detail LIKE 'error%' THEN 1 ELSE 0 END AS failed,
		        COUNT(*)
		 FROM request_child_logs
		 WHERE kind = 'emulated_tool' AND to_ref IN ('web_search', 'web_fetch')
		 GROUP BY provider_id, failed`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]WebToolCount{}
	for rows.Next() {
		var account string
		var failed int64
		var n int64
		if err := rows.Scan(&account, &failed, &n); err != nil {
			return nil, err
		}
		c := out[account] //nolint:gocritic // zero value is the right accumulator
		if failed == 1 {
			c.Failed += n
		} else {
			c.OK += n
		}
		out[account] = c
	}
	return out, rows.Err()
}
