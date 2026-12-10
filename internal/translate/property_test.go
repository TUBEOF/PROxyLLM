package translate_test

// Property tests across every client-format → upstream-format direction.
//
// The hub is the IR, so a direction is decode(src wire) → encode(dst wire) →
// decode again. The invariant checked is the one a wrong tool mapping breaks
// silently: the tool list the model sees is the list the client declared.
//
// The random source is fixed by default and overridable with
// `go test -run TestTranslationProperty -args -property-seed <n>`, so a found
// failure is reproducible.

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/anthropic"
	"github.com/tubeof/proxyllm/internal/translate/ir"
	"github.com/tubeof/proxyllm/internal/translate/ollama"
	"github.com/tubeof/proxyllm/internal/translate/openai"
)

var propertySeed = flag.Int64("property-seed", 1, "seed for the translation property tests")

type requestCodec interface {
	DecodeRequest(raw []byte) (ir.Request, error)
	EncodeRequest(req ir.Request) ([]byte, error)
}

type wireFormat struct {
	name  string
	codec requestCodec
}

func wireFormats() []wireFormat {
	return []wireFormat{
		{"openai-chat", openai.Codec{}},
		{"openai-responses", openai.ResponsesCodec{}},
		{"anthropic", anthropic.Codec{}},
		{"ollama", ollama.Codec{}},
	}
}

func randomRequest(rng *rand.Rand) ir.Request {
	n := rng.Intn(4) + 1
	tools := make([]ir.Tool, n)
	for i := range tools {
		tools[i] = ir.Tool{
			Name:        fmt.Sprintf("tool_%d_%d", rng.Intn(10000), i),
			Description: "generated tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`),
		}
	}
	return ir.Request{
		Model:     "generated-model",
		MaxTokens: rng.Intn(4096) + 1,
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "hello"}}},
		},
		Tools: tools,
	}
}

func toolNames(tools []ir.Tool) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	sort.Strings(names)
	return names
}

func TestTranslationProperty_ToolListSurvivesEveryDirection(t *testing.T) {
	formats := wireFormats()
	rng := rand.New(rand.NewSource(*propertySeed)) //nolint:gosec // deterministic by design; the seed is not a secret
	const iterations = 25

	for _, src := range formats {
		for _, dst := range formats {
			t.Run(src.name+"_to_"+dst.name, func(t *testing.T) {
				for i := 0; i < iterations; i++ {
					req := randomRequest(rng)
					want := toolNames(req.Tools)

					srcWire, err := src.codec.EncodeRequest(req)
					if err != nil {
						t.Fatalf("iteration %d (seed %d): encode %s: %v", i, *propertySeed, src.name, err)
					}
					viaSrc, err := src.codec.DecodeRequest(srcWire)
					if err != nil {
						t.Fatalf("iteration %d (seed %d): decode %s: %v", i, *propertySeed, src.name, err)
					}
					dstWire, err := dst.codec.EncodeRequest(viaSrc)
					if err != nil {
						t.Fatalf("iteration %d (seed %d): encode %s: %v", i, *propertySeed, dst.name, err)
					}
					viaDst, err := dst.codec.DecodeRequest(dstWire)
					if err != nil {
						t.Fatalf("iteration %d (seed %d): decode %s: %v", i, *propertySeed, dst.name, err)
					}

					if got := toolNames(viaDst.Tools); strings.Join(got, ",") != strings.Join(want, ",") {
						t.Fatalf("iteration %d (seed %d): tools through %s→%s = %v, want %v",
							i, *propertySeed, src.name, dst.name, got, want)
					}
					if viaDst.Model != req.Model {
						t.Fatalf("iteration %d (seed %d): model through %s→%s = %q, want %q",
							i, *propertySeed, src.name, dst.name, viaDst.Model, req.Model)
					}
				}
			})
		}
	}
}
