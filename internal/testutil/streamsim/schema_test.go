package streamsim

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/dlclark/regexp2"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

// The pinned Responses schema extract lives next to the conformance matrix and
// cites openai-openapi 2.3.0 (commit 73e5f9e, accessed 2026-11-03). The older
// golden responses-stream.sse fixture predates the required output_text
// logprobs member; the simulator follows the pinned schema.
func compileResponsesStreamSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	path := filepath.Join("..", "..", "..", "internal", "e2e", "testdata", "schemas", "openai_responses_stream.json")
	c := jsonschema.NewCompiler()
	c.UseRegexpEngine(func(s string) (jsonschema.Regexp, error) {
		re, err := regexp2.Compile(s, regexp2.ECMAScript)
		if err != nil {
			return nil, err
		}
		return &schemaRegexp{re: re}, nil
	})
	sch, err := c.Compile(path)
	if err != nil {
		t.Fatalf("compile pinned Responses schema: %v", err)
	}
	return sch
}

type schemaRegexp struct{ re *regexp2.Regexp }

func (r *schemaRegexp) MatchString(s string) bool {
	matched, err := r.re.MatchString(s)
	return err == nil && matched
}

func (r *schemaRegexp) String() string { return r.re.String() }

func validateResponsesEventSchema(t *testing.T, sch *jsonschema.Schema, raw []byte) {
	t.Helper()
	for i, ev := range dataEvents(decodeSSE(t, raw)) {
		var doc any
		if err := json.Unmarshal([]byte(ev.Data), &doc); err != nil {
			t.Fatalf("event %d %s data: %v", i, ev.Name, err)
		}
		if err := sch.Validate(doc); err != nil {
			t.Errorf("event %d (%s) violates pinned Responses schema: %v", i, ev.Name, err)
		}
	}
}

func TestResponsesStreamMatchesPinnedSchema(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = 0
		c.InterToken = 0
	})
	sch := compileResponsesStreamSchema(t)
	for _, scenario := range []string{
		ScenarioShort,
		ScenarioToolCall,
		ScenarioSlowThinking,
		ScenarioMaxTokens,
		ScenarioMidstreamError,
		ScenarioFragmented,
	} {
		t.Run(scenario, func(t *testing.T) {
			_, raw := sim.post("/v1/responses", modelFor("/v1/responses", scenario), nil, nil)
			if err := validateResponsesStream(raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			validateResponsesEventSchema(t, sch, raw)
		})
	}
}

// The schema gate must reject the two fields the older hand validator missed.
func TestResponsesSchemaNegativeControls(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = 0
		c.InterToken = 0
	})
	sch := compileResponsesStreamSchema(t)
	_, raw := sim.post("/v1/responses", modelFor("/v1/responses", ScenarioShort), nil, nil)
	events := dataEvents(decodeSSE(t, raw))

	var created map[string]any
	for _, ev := range events {
		if ev.Name == "response.created" {
			if err := json.Unmarshal([]byte(ev.Data), &created); err != nil {
				t.Fatalf("decode response.created: %v", err)
			}
			break
		}
	}
	if created == nil {
		t.Fatal("no response.created event")
	}
	resp := created["response"].(map[string]any)
	if _, ok := resp["access_programs"]; !ok {
		t.Fatal("response.created missing access_programs")
	}
	resp["access_programs"] = []any{}
	if err := sch.Validate(created); err == nil {
		t.Error("schema accepted access_programs as an array")
	}

	var added map[string]any
	for _, ev := range events {
		if ev.Name == "response.content_part.added" {
			if err := json.Unmarshal([]byte(ev.Data), &added); err != nil {
				t.Fatalf("decode content_part.added: %v", err)
			}
			break
		}
	}
	if added == nil {
		t.Fatal("no response.content_part.added event")
	}
	part := added["part"].(map[string]any)
	if _, ok := part["logprobs"]; !ok {
		t.Fatal("content_part.added part missing logprobs")
	}
	delete(part, "logprobs")
	if err := sch.Validate(added); err == nil {
		t.Error("schema accepted output_text without logprobs")
	}
}
