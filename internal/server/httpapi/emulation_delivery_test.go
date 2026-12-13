package httpapi

// Delivery of emulated rounds across the surfaces: a streaming request whose
// tools the proxy serves (claimed client web tools) receives each finished
// round while the next model call is still in flight. holdProvider holds its
// second answer until the test releases it, so a test can read what crossed
// the wire during the hold; before the round-wise delivery it was nothing.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/storage"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// holdProvider answers the first model call with a web_search call and holds
// every later call until the test releases it.
type holdProvider struct {
	calls   int
	release chan struct{}
}

func (p *holdProvider) ID() string { return "hold-main" }
func (p *holdProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Streaming: true, Tools: true}
}
func (p *holdProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *holdProvider) Complete(ctx context.Context, _ ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID:         "m1",
			StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc1", Name: "web_search", Input: []byte(`{"query":"go"}`)},
			},
		}, nil
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return ir.Response{}, ctx.Err()
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "done"}}}, nil
}

// Stream mirrors Complete for the streamed round dispatch: the first round is
// a complete tool call, the second waits for the release.
func (p *holdProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	p.calls++
	if p.calls == 1 {
		return eventStream(
			ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m1"}},
			ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.ToolCallPart{ID: "tc1", Name: "web_search"}},
			ir.StreamEvent{Type: ir.Delta, Index: 0,
				Delta: ir.DeltaPayload{Kind: ir.DeltaToolInput, PartialJSON: `{"query":"go"}`}},
			ir.StreamEvent{Type: ir.BlockStop, Index: 0},
			ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopToolUse}},
			ir.StreamEvent{Type: ir.Done},
		), func() {}, nil
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, func() {}, ctx.Err()
	}
	return eventStream(
		ir.StreamEvent{Type: ir.Start, Response: &ir.Response{ID: "m2"}},
		ir.StreamEvent{Type: ir.BlockStart, Index: 0, Part: ir.TextPart{}},
		ir.StreamEvent{Type: ir.Delta, Index: 0, Delta: ir.DeltaPayload{Kind: ir.DeltaText, Text: "done"}},
		ir.StreamEvent{Type: ir.BlockStop, Index: 0},
		ir.StreamEvent{Type: ir.MessageDelta, MessageDelta: &ir.MessageDeltaPayload{StopReason: ir.StopEndTurn}},
		ir.StreamEvent{Type: ir.Done},
	), func() {}, nil
}

// eventStream returns the events as an already-closed channel.
func eventStream(events ...ir.StreamEvent) <-chan ir.StreamEvent {
	ch := make(chan ir.StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

// newHoldEnv routes hold-model to holdProvider over an implicit model row and
// wires the web-tool account the claimed client tools are served from.
func newHoldEnv(t *testing.T) (*env, *holdProvider) {
	t.Helper()
	e := newEnv(t)
	p := &holdProvider{release: make(chan struct{})}
	t.Cleanup(func() { close(p.release) })
	e.reg.Register(p)

	ctx := context.Background()
	if err := e.store.EnsureProvider(ctx, p.ID(), "custom", "Hold Upstream"); err != nil {
		t.Fatalf("seed hold provider row: %v", err)
	}
	if err := e.store.PutModel(ctx, storage.Model{
		ID: "hold-model", ProviderID: p.ID(), Name: "hold-model",
	}); err != nil {
		t.Fatalf("seed hold model row: %v", err)
	}
	e.exec.SetEmulator(&stubEmulator{})
	e.handler.SetClientWebTools(DefaultClientWebTools())
	return e, p
}

// readUntil reads one streaming POST until marker appears in the body and
// returns everything read so far. One second bounds the wait: the held second
// model call never answers, so a buffered implementation writes nothing.
func (e *env) readUntil(t *testing.T, path, body, marker string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	chunks := make(chan []byte)
	go func() {
		defer close(chunks)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				chunks <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	var got strings.Builder
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				t.Fatalf("stream ended before %q: %q", marker, got.String())
			}
			got.Write(b)
			if strings.Contains(got.String(), marker) {
				return got.String()
			}
		case <-time.After(time.Second):
			t.Fatalf("nothing matching %q within 1s: %q", marker, got.String())
		}
	}
}

// readWSUntil reads JSON text frames until one contains marker.
func readWSUntil(t *testing.T, ctx context.Context, conn *websocket.Conn, marker string) []string {
	t.Helper()
	var frames []string
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("no frame matching %q: %v (read %v)", marker, err, frames)
		}
		if typ != websocket.MessageText {
			continue
		}
		frames = append(frames, string(data))
		for _, f := range frames {
			if strings.Contains(f, marker) {
				return frames
			}
		}
	}
}

// The per-surface request shapes: one claimed client web tool (WebSearch,
// the default client_web_tools mapping) and the hold-model route.
const (
	holdAnthropicRequest = `{
  "model": "hold-model",
  "max_tokens": 64,
  "stream": true,
  "messages": [{"role": "user", "content": "search the web"}],
  "tools": [{"name": "WebSearch", "description": "search", "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}}}]
}`

	holdResponsesRequest = `{
  "model": "hold-model",
  "input": "search the web",
  "stream": true,
  "tools": [{"type": "function", "name": "WebSearch", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}}}]
}`

	holdChatRequest = `{
  "model": "hold-model",
  "stream": true,
  "messages": [{"role": "user", "content": "search the web"}],
  "tools": [{"type": "function", "function": {"name": "WebSearch", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}}}}]
}`

	holdOllamaRequest = `{
  "model": "hold-model",
  "stream": true,
  "messages": [{"role": "user", "content": "search the web"}],
  "tools": [{"type": "function", "function": {"name": "WebSearch", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}}}}]
}`
)
