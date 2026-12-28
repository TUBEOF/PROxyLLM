package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RequestLog is one persisted request log row: route_trace keeps every
// observable routing
// decision, error_redacted is the ONLY error text that ever reaches this
// table — both feeding the WebUI log viewer.
type RequestLog struct {
	ID            int64
	Timestamp     int64
	ClientKeyID   string
	ProviderID    string
	Model         string
	Status        int
	LatencyMS     int64
	Usage         json.RawMessage
	RouteTrace    json.RawMessage
	ErrorRedacted string
	// Logs-page redesign (v5): conversation identity and surface meta.
	// ConversationID derives only for post-patch rows; ConvKey is the
	// internal grouping input (never exposed on the wire).
	ConversationID string
	ConvKey        string
	Protocol       string
	Features       json.RawMessage

	// Complete request-tracking metrics (schema v11). Every field is a
	// pointer: nil is "not recorded" (a pre-migration row, or a request
	// that never produced the value), distinct from a recorded zero.
	TTFTMS              *int64
	GenerationMS        *int64
	StopReason          *string
	ServedModel         *string
	CacheCreationTokens *int64
	ReasoningTokens     *int64
	WebSearchRequests   *int64
	WebFetchRequests    *int64
	ToolCalls           *int64
	ErrorClass          *string
	// UsageInputCacheScope records which cache buckets the upstream input
	// counter includes (InputCacheExclusive/InclusiveRead/InclusiveReadWrite)
	// for cost normalization. NULL = not recorded (pre-v12 or unknown wire).
	UsageInputCacheScope *string
	// TrackingMetricsVersion is 0 for rows written before the tracking
	// columns existed and 1 for new rows (whose nullable columns are
	// authoritative, including NULL for omitted counters).
	TrackingMetricsVersion int
}

// TrackingMetricsVersionCurrent is the version stored on every new request
// row. Legacy rows keep 0 so stats can gate the usage-JSON fallback.
const TrackingMetricsVersionCurrent = 1

// requestLogCols is the column list shared by every request_logs lister —
// the SELECT projection and the Scan target must stay in lockstep. ts is a
// timestamptz column read back as the unix seconds the API speaks.
const requestLogCols = `id, EXTRACT(EPOCH FROM ts)::bigint, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted, conversation_id, conv_key, protocol, features, ttft_ms, generation_ms, stop_reason, served_model, cache_creation_tokens, reasoning_tokens, web_search_requests, web_fetch_requests, tool_calls, error_class, usage_input_cache_scope, tracking_metrics_version`

// scanRequestLog scans one request_logs row in requestLogCols order.
func scanRequestLog(rows *sql.Rows) (RequestLog, error) {
	var l RequestLog
	var clientKeyID, providerID, model, errorRedacted sql.NullString
	var conversationID, convKey, protocol sql.NullString
	var usage, trace, features string
	var ttftMS, generationMS, cacheCreation, reasoning, webSearch, webFetch, toolCalls sql.NullInt64
	var stopReason, servedModel, errorClass sql.NullString
	var inputCacheScope sql.NullString
	var trackingVersion int
	if err := rows.Scan(&l.ID, &l.Timestamp, &clientKeyID, &providerID, &model,
		&l.Status, &l.LatencyMS, &usage, &trace, &errorRedacted,
		&conversationID, &convKey, &protocol, &features,
		&ttftMS, &generationMS, &stopReason, &servedModel,
		&cacheCreation, &reasoning, &webSearch, &webFetch, &toolCalls, &errorClass,
		&inputCacheScope, &trackingVersion); err != nil {
		return RequestLog{}, err
	}
	l.ClientKeyID = clientKeyID.String
	l.ProviderID = providerID.String
	l.Model = model.String
	l.ErrorRedacted = errorRedacted.String
	l.ConversationID = conversationID.String
	l.ConvKey = convKey.String
	l.Protocol = protocol.String
	l.Usage = json.RawMessage(usage)
	l.RouteTrace = json.RawMessage(trace)
	l.Features = json.RawMessage(features)
	l.TTFTMS = nullInt64Ptr(ttftMS)
	l.GenerationMS = nullInt64Ptr(generationMS)
	l.StopReason = nullStringPtr(stopReason)
	l.ServedModel = nullStringPtr(servedModel)
	l.CacheCreationTokens = nullInt64Ptr(cacheCreation)
	l.ReasoningTokens = nullInt64Ptr(reasoning)
	l.WebSearchRequests = nullInt64Ptr(webSearch)
	l.WebFetchRequests = nullInt64Ptr(webFetch)
	l.ToolCalls = nullInt64Ptr(toolCalls)
	l.ErrorClass = nullStringPtr(errorClass)
	l.UsageInputCacheScope = nullStringPtr(inputCacheScope)
	l.TrackingMetricsVersion = trackingVersion
	return l, nil
}

// scanRequestLogs drains the rows in requestLogCols order.
func scanRequestLogs(rows *sql.Rows) ([]RequestLog, error) {
	defer func() { _ = rows.Close() }()
	var out []RequestLog
	for rows.Next() {
		l, err := scanRequestLog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// InsertRequestLog appends one log row and returns the identity id.
// Empty usage/route_trace/features default to '{}' — a log row must always
// render valid JSON in the WebUI, never NULL.
func (s *Store) InsertRequestLog(ctx context.Context, l RequestLog) (int64, error) {
	if len(l.Usage) == 0 {
		l.Usage = json.RawMessage("{}")
	}
	if len(l.RouteTrace) == 0 {
		l.RouteTrace = json.RawMessage("{}")
	}
	if len(l.Features) == 0 {
		l.Features = json.RawMessage("{}")
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted, conversation_id, conv_key, protocol, features, ttft_ms, generation_ms, stop_reason, served_model, cache_creation_tokens, reasoning_tokens, web_search_requests, web_fetch_requests, tool_calls, error_class, usage_input_cache_scope, tracking_metrics_version)
		VALUES (to_timestamp($1::bigint), $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		RETURNING id`,
		l.Timestamp, l.ClientKeyID, l.ProviderID, l.Model, l.Status, l.LatencyMS,
		string(l.Usage), string(l.RouteTrace), l.ErrorRedacted,
		l.ConversationID, l.ConvKey, l.Protocol, string(l.Features),
		nullInt64Arg(l.TTFTMS), nullInt64Arg(l.GenerationMS),
		nullStringArg(l.StopReason), nullStringArg(l.ServedModel),
		nullInt64Arg(l.CacheCreationTokens), nullInt64Arg(l.ReasoningTokens),
		nullInt64Arg(l.WebSearchRequests), nullInt64Arg(l.WebFetchRequests),
		nullInt64Arg(l.ToolCalls), nullStringArg(l.ErrorClass),
		nullStringArg(l.UsageInputCacheScope), TrackingMetricsVersionCurrent).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// ListRequestLogs returns the newest limit rows (WebUI log viewer): ts
// descending, id descending as the tie-break so equal timestamps keep a
// stable insertion order.
func (s *Store) ListRequestLogs(ctx context.Context, limit int) ([]RequestLog, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+requestLogCols+`
		FROM request_logs
		ORDER BY ts DESC, id DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return scanRequestLogs(rows)
}

// RequestLogFilter selects request-log rows for the WebUI log viewer. The
// zero value matches everything; filters AND together. Status/…Since/Until
// of 0 mean "no constraint" (timestamps are unix seconds).
type RequestLogFilter struct {
	Model       string
	ProviderID  string
	ServedModel string
	ClientKeyID string
	Protocol    string
	Status      int
	// StatusClass is 0 (no constraint) or 1..5 for 1xx..5xx.
	StatusClass int
	// Tool filters on recorded tool activity: "client", "web_search",
	// "web_fetch", "web" (either web tool) or "any" (client or web).
	Tool  string
	Since int64
	Until int64
}

// ListRequestLogsAfter returns rows with id > after (the live-feed
// cursor: the page polls its last-seen id for newer rows), newest-first,
// limited. Filter semantics match the page query.
func (s *Store) ListRequestLogsAfter(ctx context.Context, f RequestLogFilter, limit int, after int64) ([]RequestLog, error) {
	if limit <= 0 {
		limit = 50
	}
	where, args := f.whereClause()
	if where == "" {
		where = " WHERE id > $1"
	} else {
		where += fmt.Sprintf(" AND id > $%d", len(args)+1)
	}
	args = append(args, after)
	q := `SELECT ` + requestLogCols + ` FROM request_logs` + where + //nolint:gosec // where is built from fixed literals only
		fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args)+1)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return scanRequestLogs(rows)
}

// RecentConversation returns the conversation_id of the newest row with the
// same client key and conv_key whose ts is within `within` seconds of `ts`
// ("" when none): the rolling-window conversation assignment of the
// Logs-page redesign. The window keeps "same system prompt, different
// conversation a week later" from merging forever without any wall-clock
// state in the render path.
func (s *Store) RecentConversation(ctx context.Context, clientKeyID, convKey string, ts, within int64) (string, error) {
	var convID sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT conversation_id
		FROM request_logs
		WHERE client_key_id = $1 AND conv_key = $2 AND conversation_id != ''
			AND ts >= to_timestamp($3::bigint) AND ts <= to_timestamp($4::bigint)
		ORDER BY id DESC
		LIMIT 1`,
		clientKeyID, convKey, ts-within, ts).Scan(&convID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return convID.String, nil
}

// ListRequestLogsPage returns one page of newest-first rows plus the total
// number of matching rows (so the UI can render page links without a second
// query per page). limit<=0 defaults to 50; offset is 0-based; an offset
// past the end is an empty page, not an error.
func (s *Store) ListRequestLogsPage(ctx context.Context, f RequestLogFilter, limit, offset int) ([]RequestLog, int, error) {
	if limit <= 0 {
		limit = 50
	}

	where, args := f.whereClause()
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM request_logs`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	// whereClause emits only fixed literals (values stay placeholders), so
	// no user-controlled text can enter the SQL string.
	q := `SELECT ` + requestLogCols + ` FROM request_logs` + where + //nolint:gosec // where is built from fixed literals only
		fmt.Sprintf(` ORDER BY ts DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2)
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	logs, err := scanRequestLogs(rows)
	if err != nil {
		return nil, 0, err
	}
	return logs, total, nil
}

// whereClause renders the filter as a SQL WHERE prefix plus positional
// args. Zero-valued fields contribute nothing (they mean "no constraint").
func (f RequestLogFilter) whereClause() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, arg any) {
		args = append(args, arg)
		conds = append(conds, fmt.Sprintf(cond, len(args)))
	}
	if f.Model != "" {
		add("model = $%d", f.Model)
	}
	if f.ProviderID != "" {
		add("provider_id = $%d", f.ProviderID)
	}
	if f.ServedModel != "" {
		add("served_model = $%d", f.ServedModel)
	}
	if f.ClientKeyID != "" {
		add("client_key_id = $%d", f.ClientKeyID)
	}
	if f.Protocol != "" {
		add("protocol = $%d", f.Protocol)
	}
	if f.Status != 0 {
		add("status = $%d", f.Status)
	}
	if f.StatusClass >= 1 && f.StatusClass <= 5 {
		lo := f.StatusClass * 100
		add("status >= $%d", lo)
		add("status < $%d", lo+100)
	}
	switch f.Tool {
	case "client":
		conds = append(conds, "tool_calls > 0")
	case "web_search":
		conds = append(conds, "web_search_requests > 0")
	case "web_fetch":
		conds = append(conds, "web_fetch_requests > 0")
	case "web":
		conds = append(conds, "(web_search_requests > 0 OR web_fetch_requests > 0)")
	case "any":
		conds = append(conds, "(tool_calls > 0 OR web_search_requests > 0 OR web_fetch_requests > 0)")
	}
	if f.Since != 0 {
		add("ts >= to_timestamp($%d::bigint)", f.Since)
	}
	if f.Until != 0 {
		add("ts <= to_timestamp($%d::bigint)", f.Until)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullInt64Arg(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullStringArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
