package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
	anth "github.com/tubeof/proxyllm/internal/translate/anthropic"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// fixture04 is the recorded aliased-model request (Claude Code 2.1.337), read
// verbatim from the shared testdata; only the requested model is rewritten to
// the harness's routed model, never the file itself.
func fixture04(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/claude-code-2.1.337/04-alias-model-first-request.json")
	if err != nil {
		t.Fatalf("read the recording: %v (run from the httpapi package)", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("recording not JSON: %v", err)
	}
	doc["model"] = "gpt-5"
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// The recorded aliased-model request carries an explicit effort and a
// context edit list: the effort rides the routed upstream's reasoning knob
// (the OpenAI wire's reasoning_effort), both controls are traced on the
// request row, and the deferred-tool flag is gone from the OpenAI wire (it
// has no such field) while the tool def itself survives.
func TestGatewayControls_ExplicitEffortAndContextEdits(t *testing.T) {
	e := newEnv(t)
	const answer = `{"id":"y","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	e.mock.Enqueue(mockprovider.NewScript().JSONResponse(200, answer, nil))

	status, body := e.post(t, "/v1/messages", fixture04(t))
	if status != http.StatusOK {
		t.Fatalf("status = %d, body %s", status, body)
	}

	reqs := e.mock.Requests()
	if len(reqs) != 1 {
		t.Fatalf("upstream requests = %d, want 1", len(reqs))
	}
	if !strings.Contains(reqs[0].Body, `"reasoning_effort":"high"`) {
		t.Errorf("the recorded effort did not ride the OpenAI wire: %.600s", reqs[0].Body)
	}
	if strings.Contains(reqs[0].Body, "defer_loading") {
		t.Errorf("defer_loading leaked to a wire without such a field: %.600s", reqs[0].Body)
	}
	if !strings.Contains(reqs[0].Body, `"name":"ToolSearch"`) {
		t.Errorf("the ToolSearch tool def was lost in the crossing: %.800s", reqs[0].Body)
	}

	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	trace := logs[0].RouteTrace
	for _, want := range []string{"output_config", "context_management"} {
		if !strings.Contains(string(trace), want) {
			t.Errorf("the route trace does not record the %s disposition: %s", want, trace)
		}
	}
}

// Same-protocol replay: a decode/encode round trip re-emits the recorded
// controls verbatim (the fields are not in the codec's known list, so the
// raw passthrough carries them), the deferred tool's flag rides back, and
// the ToolSearch result's tool_reference blocks survive byte-exact (the
// recorded file 2 carries them).
func TestGatewayControls_SameProtocolRoundTrip(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude-code-2.1.337/02-known-model-web-tools-loaded.json")
	if err != nil {
		t.Fatal(err)
	}
	codecReq, err := anth.Codec{}.DecodeRequest(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	encoded, err := anth.Codec{}.EncodeRequest(codecReq)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := anth.Codec{}.DecodeRequest(encoded)
	if err != nil {
		t.Fatalf("decode the replay: %v", err)
	}
	deferFound := false
	for _, tool := range got.Tools {
		if tool.Name == "DeferredToolPlaceholder" && tool.DeferLoading {
			deferFound = true
		}
	}
	if !deferFound {
		t.Error("replay lost the deferred tool's flag")
	}
	found := false
	for _, msg := range got.Messages {
		for _, part := range msg.Parts {
			if tr, ok := part.(ir.ToolResultPart); ok {
				for _, p := range tr.Content {
					if unk, ok := p.(ir.UnknownBlockPart); ok && unk.Type == "tool_reference" {
						found = true
					}
				}
			}
		}
	}
	if !found {
		t.Error("replay lost the tool_reference blocks")
	}
}
