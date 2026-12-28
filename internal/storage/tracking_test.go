package storage

import (
	"context"
	"encoding/json"
	"testing"
)

func i64(v int64) *int64   { return &v }
func str(v string) *string { return &v }

// Spec: the complete request-tracking columns are additive and nullable;
// a recorded zero and "not recorded" (nil) must round-trip distinctly.

func TestRequestLog_TrackingMetricsRoundTrip(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()

	zero := int64(0)
	_, err := s.InsertRequestLog(ctx, RequestLog{
		Timestamp:            1760000000,
		ClientKeyID:          "key-1",
		ProviderID:           "codex-1",
		Model:                "gpt-5",
		Status:               200,
		LatencyMS:            900,
		Usage:                json.RawMessage(`{"input_tokens":1250,"output_tokens":77,"cache_creation_input_tokens":10,"cache_read_input_tokens":8192,"reasoning_tokens":5}`),
		TTFTMS:               i64(120),
		GenerationMS:         i64(780),
		StopReason:           str("tool_use"),
		ServedModel:          str("gpt-5-2025-08-07"),
		CacheCreationTokens:  i64(10),
		ReasoningTokens:      i64(5),
		WebSearchRequests:    i64(2),
		WebFetchRequests:     i64(0),
		ToolCalls:            i64(1),
		ErrorClass:           str("server_error"),
		UsageInputCacheScope: str(InputCacheInclusiveReadWrite),
	})
	if err != nil {
		t.Fatalf("InsertRequestLog: %v", err)
	}
	_, err = s.InsertRequestLog(ctx, RequestLog{
		Timestamp: 1760000001, Status: 200, LatencyMS: 1,
		Usage:     json.RawMessage(`{"input_tokens":0,"output_tokens":0}`),
		ToolCalls: &zero,
	})
	if err != nil {
		t.Fatal(err)
	}

	logs, err := s.ListRequestLogs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("logs = %d, want 2", len(logs))
	}
	full := logs[1]
	if full.TTFTMS == nil || *full.TTFTMS != 120 || full.GenerationMS == nil || *full.GenerationMS != 780 ||
		full.StopReason == nil || *full.StopReason != "tool_use" ||
		full.ServedModel == nil || *full.ServedModel != "gpt-5-2025-08-07" ||
		full.CacheCreationTokens == nil || *full.CacheCreationTokens != 10 ||
		full.ReasoningTokens == nil || *full.ReasoningTokens != 5 ||
		full.WebSearchRequests == nil || *full.WebSearchRequests != 2 ||
		full.WebFetchRequests == nil || *full.WebFetchRequests != 0 ||
		full.ToolCalls == nil || *full.ToolCalls != 1 ||
		full.ErrorClass == nil || *full.ErrorClass != "server_error" ||
		full.UsageInputCacheScope == nil || *full.UsageInputCacheScope != InputCacheInclusiveReadWrite {
		t.Errorf("tracking metrics round-trip mismatch: %+v", full)
	}
	// Recorded zero stays a non-nil zero.
	partial := logs[0]
	if partial.ToolCalls == nil || *partial.ToolCalls != 0 {
		t.Errorf("recorded tool_calls=0 = %v, want non-nil 0", partial.ToolCalls)
	}
	if partial.TTFTMS != nil || partial.StopReason != nil || partial.ErrorClass != nil {
		t.Errorf("unrecorded metrics must stay nil: %+v", partial)
	}
	if full.TrackingMetricsVersion != TrackingMetricsVersionCurrent || partial.TrackingMetricsVersion != TrackingMetricsVersionCurrent {
		t.Errorf("new row tracking versions = %d/%d, want %d", full.TrackingMetricsVersion, partial.TrackingMetricsVersion, TrackingMetricsVersionCurrent)
	}
}

// A pre-v11 row inserted with only the old columns reads every new metric as
// null, not zero.
func TestRequestLog_OldRowReadsNotRecorded(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO request_logs (ts, client_key_id, provider_id, model, status, latency_ms, usage, route_trace, error_redacted)
		VALUES (to_timestamp(1760000000), 'old-key', 'codex-1', 'gpt-5', 200, 500,
		        '{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}', '{}', '')`); err != nil {
		t.Fatalf("insert old row: %v", err)
	}
	logs, err := s.ListRequestLogs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(logs))
	}
	l := logs[0]
	if l.TTFTMS != nil || l.GenerationMS != nil || l.StopReason != nil || l.ServedModel != nil ||
		l.CacheCreationTokens != nil || l.ReasoningTokens != nil ||
		l.WebSearchRequests != nil || l.WebFetchRequests != nil ||
		l.ToolCalls != nil || l.ErrorClass != nil || l.UsageInputCacheScope != nil ||
		l.TrackingMetricsVersion != 0 {
		t.Errorf("old row must read all new metrics as nil and version 0: %+v", l)
	}
	if string(l.Usage) == "{}" || len(l.Usage) == 0 {
		t.Errorf("old usage JSON must stay readable: %s", l.Usage)
	}
}

func TestRequestLog_AdditiveFilters(t *testing.T) {
	s := openTokenStore(t)
	ctx := context.Background()

	type row struct {
		key      string
		protocol string
		served   string
		status   int
		tools    *int64
		web      *int64
	}
	rows := []row{
		{"key-a", "anthropic", "claude-sonnet-5", 200, i64(1), i64(0)},
		{"key-b", "openai", "gpt-5", 429, i64(0), i64(2)},
		{"key-a", "openai", "gpt-5-mini", 500, nil, nil},
		{"key-b", "ollama", "glm-5.3", 404, i64(0), i64(0)},
	}
	for i, r := range rows {
		if _, err := s.InsertRequestLog(ctx, RequestLog{
			Timestamp:         int64(1000 + i),
			ClientKeyID:       r.key,
			ProviderID:        "codex-1",
			Model:             "requested-model",
			ServedModel:       str(r.served),
			Protocol:          r.protocol,
			Status:            r.status,
			LatencyMS:         1,
			ToolCalls:         r.tools,
			WebSearchRequests: r.web,
			WebFetchRequests:  i64(0),
		}); err != nil {
			t.Fatal(err)
		}
	}

	count := func(f RequestLogFilter) int {
		_, total, err := s.ListRequestLogsPage(ctx, f, 50, 0)
		if err != nil {
			t.Fatalf("ListRequestLogsPage(%+v): %v", f, err)
		}
		return total
	}
	if got := count(RequestLogFilter{ClientKeyID: "key-a"}); got != 2 {
		t.Errorf("client_key_id filter = %d, want 2", got)
	}
	if got := count(RequestLogFilter{Protocol: "openai"}); got != 2 {
		t.Errorf("protocol filter = %d, want 2", got)
	}
	if got := count(RequestLogFilter{ServedModel: "gpt-5"}); got != 1 {
		t.Errorf("served_model filter = %d, want 1", got)
	}
	if got := count(RequestLogFilter{StatusClass: 5}); got != 1 {
		t.Errorf("status_class 5xx filter = %d, want 1", got)
	}
	if got := count(RequestLogFilter{Tool: "client"}); got != 1 {
		t.Errorf("tool=client filter = %d, want 1", got)
	}
	if got := count(RequestLogFilter{Tool: "web"}); got != 1 {
		t.Errorf("tool=web filter = %d, want 1", got)
	}
	if got := count(RequestLogFilter{Tool: "any"}); got != 2 {
		t.Errorf("tool=any filter = %d, want 2", got)
	}
	if got := count(RequestLogFilter{ClientKeyID: "key-a", Protocol: "openai"}); got != 1 {
		t.Errorf("combined filter = %d, want 1", got)
	}
}
