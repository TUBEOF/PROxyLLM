package anthropic

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// The recorded Claude Code 2.1.337 requests (testdata/claude-code-2.1.337/)
// are the reference for the gateway surface: every top-level field the CLI
// sends must be in the field list below, each named with what the proxy does
// with it, and each fixture must decode cleanly. A field without an entry
// fails the test — the reference grew a field, and this surface must say
// what it does before it ships anything else.
//
// Header facts are deliberately absent from the fixtures (only bodies were
// recorded): no test may depend on a particular anthropic-beta value.

// recordedFields is the complete list: field → disposition. "processed" = it
// reaches behavior (decoded into the IR and acted on); "ignored" = decoded,
// verified, and deliberately inert (the reference behavior it selects equals
// what the proxy already does); "unsupported" = recognized and traced, the
// request still serves.
var recordedFields = map[string]string{
	"model":              "processed",
	"messages":           "processed",
	"system":             "processed",
	"tools":              "processed",
	"metadata":           "processed",
	"max_tokens":         "processed",
	"stream":             "processed",
	"thinking":           "processed",
	"context_management": "processed",
	"output_config":      "processed",
}

func fixtureFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", "..", "server", "httpapi", "testdata", "claude-code-2.1.337"))
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	var files []string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			files = append(files, e.Name())
		}
	}
	if len(files) < 4 {
		t.Fatalf("only %d recorded fixtures found, want the four runs", len(files))
	}
	return files
}

func TestClaudeCodeRecording_EveryTopLevelFieldHasADisposition(t *testing.T) {
	for _, f := range fixtureFiles(t) {
		raw, err := os.ReadFile(filepath.Join("..", "..", "server", "httpapi", "testdata", "claude-code-2.1.337", f)) //nolint:gosec // constant fixture paths from the shared testdata
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: not JSON: %v", f, err)
		}
		for field := range doc {
			disp, ok := recordedFields[field]
			if !ok {
				t.Errorf("%s: top-level field %q has no disposition entry — extend recordedFields and the handling before shipping", f, field)
				continue
			}
			switch disp {
			case "processed", "ignored", "unsupported":
			default:
				t.Errorf("%s: field %q has an unknown disposition %q", f, field, disp)
			}
		}
	}
}

// Every recorded fixture decodes: the codec accepts the deferred-tool shape
// (a placeholder tool with defer_loading), a role:"system" message inside
// messages, and the extended request controls — without erroring, dropping
// the tool list or inventing failures.
func TestClaudeCodeRecording_Decodes(t *testing.T) {
	for _, f := range fixtureFiles(t) {
		raw, err := os.ReadFile(filepath.Join("..", "..", "server", "httpapi", "testdata", "claude-code-2.1.337", f)) //nolint:gosec // constant fixture paths from the shared testdata
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: not JSON: %v", f, err)
		}
		req, err := Codec{}.DecodeRequest(raw)
		if err != nil {
			t.Fatalf("DecodeRequest %s: %v", f, err)
		}
		if req.Model == "" || len(req.Messages) == 0 {
			t.Fatalf("%s: decode lost the essentials: model=%q messages=%d", f, req.Model, len(req.Messages))
		}
		// The tool list survives: a placeholder tool must not cost the rest.
		clientTools := 0
		for _, tool := range req.Tools {
			if tool.Type == "" {
				clientTools++
			}
		}
		if clientTools == 0 {
			t.Fatalf("%s: no client tools decoded", f)
		}
	}
}

// A recorded placeholder tool carries defer_loading — the flag is part of
// the tool identity the reference sends and must ride the IR (and, on a
// same-protocol re-encode, the wire) rather than being mistaken for schema
// noise (D behavior: passed to an Anthropic upstream, removed with a trace
// event elsewhere).
func TestClaudeCodeRecording_DeferLoadingRidesTheIR(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "server", "httpapi", "testdata", "claude-code-2.1.337", "04-alias-model-first-request.json"))
	// #nosec G304 -- a constant fixture name from the shared testdata
	if err != nil {
		t.Fatal(err)
	}
	req, err := Codec{}.DecodeRequest(raw)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	found := false
	for _, tool := range req.Tools {
		if tool.Name == "DeferredToolPlaceholder" {
			found = true
			if !tool.DeferLoading {
				t.Error("DeferredToolPlaceholder decoded with defer_loading lost")
			}
		}
	}
	if !found {
		t.Error("DeferredToolPlaceholder missing from the decoded tools")
	}
}

// The recorded request 2 carries a ToolSearch tool_result whose content array
// holds tool_reference blocks — a block type the codec does not model. A
// decode must accept them (same-protocol passthrough, verbatim) and never
// report them as malformed input.
func TestClaudeCodeRecording_ToolReferenceBlocksDecode(t *testing.T) {
	for _, f := range []string{"02-known-model-web-tools-loaded.json", "03-known-model-after-client-webfetch.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "server", "httpapi", "testdata", "claude-code-2.1.337", f)) //nolint:gosec // constant fixture paths from the shared testdata
		if err != nil {
			t.Fatal(err)
		}
		req, err := Codec{}.DecodeRequest(raw)
		if err != nil {
			t.Fatalf("DecodeRequest %s: %v", f, err)
		}
		found := false
		for _, msg := range req.Messages {
			for _, part := range msg.Parts {
				if tr, ok := part.(ir.ToolResultPart); ok {
					for _, p := range tr.Content {
						if unk, ok := p.(ir.UnknownBlockPart); ok && unk.Type == "tool_reference" && len(unk.Raw) > 0 {
							found = true
						}
					}
				}
			}
		}
		if !found {
			t.Errorf("%s: the ToolSearch tool_reference content did not survive the decode", f)
		}
	}
}
