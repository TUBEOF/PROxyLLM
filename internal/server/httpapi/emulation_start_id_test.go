package httpapi

// The id an emulated stream's start event carries: every wire mints its own
// message id shape (the Chat chunk id `chatcmpl-`, the Responses response id
// `resp_`, the Anthropic message id `msg_`), so no surface answers with
// another wire's prefix.

import (
	"encoding/json"
	"strings"
	"testing"
)

// The client-tool request each wire speaks, so the model's first round is a
// claimed WebSearch call the proxy answers itself (the emulation loop).
const (
	startIDChatRequest = `{"model":"hold-model","stream":true,"messages":[{"role":"user","content":"search the web"}],` +
		`"tools":[{"type":"function","function":{"name":"WebSearch","description":"search","parameters":{"type":"object","properties":{"query":{"type":"string"}}}}}]}`
	startIDResponsesRequest = `{"model":"hold-model","stream":true,"input":"search the web",` +
		`"tools":[{"type":"function","name":"WebSearch","description":"search","parameters":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
	startIDAnthropicRequest = `{"model":"hold-model","stream":true,"max_tokens":256,"messages":[{"role":"user","content":"search the web"}],` +
		`"tools":[{"name":"WebSearch","description":"search","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}}]}`
)

// firstDataObject returns the decoded first data line of an SSE body (each
// wire's stream opens with its start event).
func firstDataObject(t *testing.T, doc string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &obj); err != nil {
			t.Fatalf("first client event %q is not a JSON object: %v", line, err)
		}
		return obj
	}
	t.Fatalf("no data line in %q", doc)
	return nil
}

// TestEmulatedStream_ChatWireStartID: the chat wire's start chunk names the
// stream with the Chat prefix, never the executor-side `msg_` the upstream
// messages carry.
func TestEmulatedStream_ChatWireStartID(t *testing.T) {
	e, _ := newHoldEnv(t)
	body := e.readUntil(t, "/v1/chat/completions", startIDChatRequest, `"chat.completion.chunk"`)
	obj := firstDataObject(t, body)
	if got, _ := obj["id"].(string); !strings.HasPrefix(got, "chatcmpl-") {
		t.Fatalf("chat start chunk id = %q, want a chatcmpl- prefix", got)
	}
}

// TestEmulatedStream_ResponsesWireStartID: the Responses wire's created event
// names the stream with the Responses prefix. The stream opens before any
// upstream message exists, so the writer mints it.
func TestEmulatedStream_ResponsesWireStartID(t *testing.T) {
	e, _ := newHoldEnv(t)
	body := e.readUntil(t, "/v1/responses", startIDResponsesRequest, `"response.created"`)
	obj := firstDataObject(t, body)
	resp, _ := obj["response"].(map[string]any)
	if resp == nil {
		t.Fatalf("response.created carries no response snapshot: %v", obj)
	}
	if got, _ := resp["id"].(string); !strings.HasPrefix(got, "resp_") {
		t.Fatalf("response.created id = %q, want a resp_ prefix", got)
	}
}

// TestEmulatedStream_AnthropicWireStartID: the Anthropic wire's message_start
// keeps its msg_ prefix.
func TestEmulatedStream_AnthropicWireStartID(t *testing.T) {
	e, _ := newHoldEnv(t)
	body := e.readUntil(t, "/v1/messages", startIDAnthropicRequest, `"message_start"`)
	obj := firstDataObject(t, body)
	msg, _ := obj["message"].(map[string]any)
	if msg == nil {
		t.Fatalf("message_start carries no message: %v", obj)
	}
	if got, _ := msg["id"].(string); !strings.HasPrefix(got, "msg_") {
		t.Fatalf("message_start id = %q, want a msg_ prefix", got)
	}
}
