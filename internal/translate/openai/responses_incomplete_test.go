// A truncated Responses stream is terminal-incomplete, not complete. The
// streaming reference defines `response.incomplete` as the terminal event
// with `status:"incomplete"` and `incomplete_details.reason:"max_output_tokens"`
// (developers.openai.com/api/reference/resources/responses, accessed
// 2026-12-06): the non-streaming envelope already renders this shape
// (EncodeResponse), so a stream ending on a max-tokens stop must match it —
// the ChatGPT/Codex backend terminates a truncated answer with the
// incomplete event, and `response.completed` would tell clients the answer
// is whole.
package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

type incompleteBuffer struct {
	b strings.Builder
}

func (w *incompleteBuffer) Write(p []byte) (int, error) { return w.b.Write(p) }
func (w *incompleteBuffer) Flush()                      {}

func TestResponsesStream_MaxTokensEndsIncomplete(t *testing.T) {
	sink := &incompleteBuffer{}
	enc := NewResponsesStreamEncoder(sink)
	ctx := t.Context()
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "r", Model: "m"}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := enc.Write(ctx, ir.StreamEvent{Type: ir.MessageDelta,
		MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopMaxTokens}}); err != nil {
		t.Fatalf("message delta: %v", err)
	}
	out := sink.b.String()
	if strings.Contains(out, "response.completed") {
		t.Errorf("truncated stream ended with response.completed: %s", out)
	}
	for _, want := range []string{`"type":"response.incomplete"`, `"status":"incomplete"`, `"reason":"max_output_tokens"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %s: %s", want, out)
		}
	}
}

// incomplete_details.reason discriminates the stop cause (pinned schema
// 2.3.0 enum: max_output_tokens, max_messages, content_filter, steered —
// internal/e2e/testdata/schemas/openai_responses.meta.json). Only
// max_output_tokens is a token cut-off; content_filter maps to the IR content
// filter, and steered (safe-boundary WebSocket pause) and max_messages
// (message-limit cut-off) are resumable pauses. An absent or unknown reason
// keeps the conservative max_tokens default. Non-streaming and streaming
// decode the same snapshot.
func TestResponsesDecode_IncompleteReasonDiscriminates(t *testing.T) {
	cases := []struct {
		reason string
		want   ir.StopReason
	}{
		{"max_output_tokens", ir.StopMaxTokens},
		{"content_filter", ir.StopContentFilter},
		{"steered", ir.StopPauseTurn},
		{"max_messages", ir.StopPauseTurn},
		{"unknown_reason", ir.StopMaxTokens},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			raw := []byte(`{"id":"resp_1","object":"response","status":"incomplete","model":"gpt-5","incomplete_details":{"reason":"` + tc.reason + `"},"output":[]}`)
			resp, err := ResponsesCodec{}.DecodeResponse(raw)
			if err != nil {
				t.Fatalf("DecodeResponse: %v", err)
			}
			if resp.StopReason != tc.want {
				t.Errorf("non-streaming stop reason = %q, want %q", resp.StopReason, tc.want)
			}

			wire := "event: response.incomplete\n" +
				`data: {"type":"response.incomplete","response":` + string(raw) + "}\n\n"
			got := drainResponsesStream(t, wire)
			wantStop := ir.StopReason("")
			for _, ev := range got {
				if ev.Type == ir.MessageDelta && ev.MessageDelta != nil {
					wantStop = ev.MessageDelta.StopReason
				}
			}
			if wantStop != tc.want {
				t.Errorf("streaming stop reason = %q, want %q", wantStop, tc.want)
			}
		})
	}
}

// drainResponsesStream runs the Responses stream decoder over wire and
// returns every canonical event.
func drainResponsesStream(t *testing.T, wire string) []ir.StreamEvent {
	t.Helper()
	dec := NewResponsesStreamDecoder(strings.NewReader(wire))
	var out []ir.StreamEvent
	for {
		ev, err := dec.Read(t.Context())
		if err != nil {
			break
		}
		out = append(out, ev)
	}
	return out
}

// The non-streaming and streaming encoders render the same incomplete
// reasons: max_output_tokens for a token cut-off and content_filter for the
// safety filter.
func TestResponsesEncode_IncompleteReasons(t *testing.T) {
	check := func(t *testing.T, raw string, wantReason string) {
		t.Helper()
		var body struct {
			Status            string `json:"status"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
		}
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatalf("decode snapshot: %v (%s)", err, raw)
		}
		if body.Status != "incomplete" || body.IncompleteDetails == nil || body.IncompleteDetails.Reason != wantReason {
			t.Errorf("status/details = %q/%+v, want incomplete/%q (%s)", body.Status, body.IncompleteDetails, wantReason, raw)
		}
	}

	for _, tc := range []struct {
		stop ir.StopReason
		want string
	}{
		{ir.StopMaxTokens, "max_output_tokens"},
		{ir.StopContentFilter, "content_filter"},
		{ir.StopPauseTurn, "steered"},
	} {
		out, err := ResponsesCodec{}.EncodeResponse(ir.Response{ID: "r", Model: "m", StopReason: tc.stop})
		if err != nil {
			t.Fatalf("EncodeResponse(%s): %v", tc.stop, err)
		}
		check(t, string(out), tc.want)

		sink := &incompleteBuffer{}
		enc := NewResponsesStreamEncoder(sink)
		ctx := t.Context()
		if err := enc.Write(ctx, ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "r", Model: "m"}}); err != nil {
			t.Fatalf("stream start: %v", err)
		}
		if err := enc.Write(ctx, ir.StreamEvent{Type: ir.MessageDelta,
			MessageDelta: &ir.MessageDeltaPayload{StopReason: tc.stop}}); err != nil {
			t.Fatalf("stream delta: %v", err)
		}
		outWire := sink.b.String()
		if !strings.Contains(outWire, `"type":"response.incomplete"`) {
			t.Errorf("stream missing response.incomplete: %s", outWire)
		}
		check(t, lastSnapshotJSON(t, outWire), tc.want)
	}
}

// lastSnapshotJSON extracts the .response snapshot of the terminal
// response.completed/response.incomplete event.
func lastSnapshotJSON(t *testing.T, wire string) string {
	t.Helper()
	idx := strings.LastIndex(wire, `"response":`)
	if idx < 0 {
		t.Fatalf("no response snapshot in %s", wire)
	}
	start := strings.Index(wire[idx:], "{")
	if start < 0 {
		t.Fatalf("no object after response in %s", wire)
	}
	start += idx
	depth := 0
	for i := start; i < len(wire); i++ {
		switch wire[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return wire[start : i+1]
			}
		}
	}
	t.Fatalf("unterminated snapshot in %s", wire)
	return ""
}
