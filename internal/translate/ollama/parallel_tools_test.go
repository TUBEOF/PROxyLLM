// Parallel tool calls on the Ollama /api/chat stream. The NDJSON contract
// delivers each tool call as its own tool_calls entry (docs.ollama.com, and
// the same shape the /api/chat response fixture carries) — one entry per
// call, so each call is its own IR block and neither is lost:
// (accessed 2026-12-06).
package ollama

import (
	"context"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

func drainOllama(t *testing.T, nd string) []ir.StreamEvent {
	t.Helper()
	dec := NewStreamDecoder(strings.NewReader(nd))
	var out []ir.StreamEvent
	for {
		ev, err := dec.Read(context.Background())
		if err != nil {
			return out
		}
		out = append(out, ev)
	}
}

func TestOllamaStream_ParallelToolCallsGetTheirOwnBlocks(t *testing.T) {
	nd := `{"model":"m","message":{"role":"assistant","tool_calls":[` +
		`{"function":{"name":"Read","arguments":{"path":"a"}}},` +
		`{"function":{"name":"WebFetch","arguments":{"url":"b"}}}]},"done":false}` + "\n" +
		`{"model":"m","done":true,"done_reason":"tool_calls"}` + "\n"
	evs := drainOllama(t, nd)
	starts := map[int]string{}
	var args []string
	var stops int
	for _, ev := range evs {
		switch {
		case ev.Type == ir.BlockStart:
			tc, ok := ev.Part.(ir.ToolCallPart)
			if !ok {
				continue
			}
			if _, dup := starts[ev.Index]; dup {
				t.Errorf("two BlockStart on index %d", ev.Index)
			}
			starts[ev.Index] = tc.Name
		case ev.Type == ir.Delta && ev.Delta.Kind == ir.DeltaToolInput:
			args = append(args, ev.Delta.PartialJSON)
		case ev.Type == ir.BlockStop:
			stops++
		}
	}
	if len(starts) != 2 || starts[0] != "Read" || starts[1] != "WebFetch" {
		t.Fatalf("tool blocks = %v, want {0:Read 1:WebFetch}", starts)
	}
	if len(args) != 2 || args[0] != `{"path":"a"}` || args[1] != `{"url":"b"}` {
		t.Fatalf("tool input deltas = %v, want both calls' arguments", args)
	}
	if stops < 2 {
		t.Fatalf("block stops = %d, want one per tool block", stops)
	}
}
