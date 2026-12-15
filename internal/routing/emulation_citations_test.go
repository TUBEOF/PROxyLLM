package routing_test

// The citations an answer carries for the proxy's own web tools: the sources
// are the search results and the fetched page the executor answered for THIS
// request, and each is resolved at the character span where the answer names
// it. The complete path pins them on the response's text part; the streaming
// path pins them on the BlockStop event that closes the text block (the
// OpenAI Responses encoder reads them there; every other wire ignores the
// field).

import (
	"context"
	"reflect"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

const citationsRoutingAnswer = "See https://go.dev/dl/ and https://example.com/article."

func citationsRoutingWant() []ir.Annotation {
	return []ir.Annotation{
		{URL: "https://go.dev/dl/", Title: "Go Downloads", Start: 4, End: 22},
		{URL: "https://example.com/article", Title: "Article", Start: 27, End: 54},
	}
}

// citationProvider asks for one search and one fetch, then answers with both
// addresses in the text.
type citationProvider struct{ calls int }

func (p *citationProvider) ID() string { return "citation" }
func (p *citationProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *citationProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *citationProvider) answer() ir.Response {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID:         "m1",
			StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc1", Name: "web_search", Input: []byte(`{"query":"go"}`)},
				ir.ToolCallPart{ID: "tc2", Name: "web_fetch", Input: []byte(`{"url":"https://example.com/article"}`)},
			},
		}
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn,
		Content: []ir.Part{ir.TextPart{Text: citationsRoutingAnswer}}}
}

func (p *citationProvider) Complete(context.Context, ir.Request) (ir.Response, error) {
	return p.answer(), nil
}

func (p *citationProvider) Stream(context.Context, ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return responseStream(p.answer()), func() {}, nil
}

// citationsRoutingRequest enables both emulated families; the fetched URL
// rides the user message, as the prior-context guard requires.
func citationsRoutingRequest(stream bool) ir.Request {
	return ir.Request{
		Model:  "m",
		Stream: stream,
		Tools: []ir.Tool{
			{Name: "web_search", ServerTool: &ir.ServerToolConfig{MaxUses: 5}, Emulated: true},
			{Name: "web_fetch", ServerTool: &ir.ServerToolConfig{MaxUses: 5}, Emulated: true},
		},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{
				Text: "search for go and read https://example.com/article",
			}}},
		},
	}
}

func citationsRoutingEmulator() *fakeEmulator {
	return &fakeEmulator{
		searchAnswers: []string{`[{"URL":"https://go.dev/dl/","Title":"Go Downloads","Snippet":"Download Go."}]`},
		fetchAnswers: []string{`{
			"URL":"https://example.com/article","Title":"Article",
			"Source":"text","MediaType":"text/plain","Data":"Body text."
		}`},
	}
}

func TestExecute_TextPartCarriesSourceCitations(t *testing.T) {
	e := roundTripExecutor(&citationProvider{}, citationsRoutingEmulator())
	resp, _, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "citation"}}, citationsRoutingRequest(false))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var text *ir.TextPart
	for _, part := range resp.Content {
		if tp, ok := part.(ir.TextPart); ok {
			text = &tp
		}
	}
	if text == nil {
		t.Fatalf("response carries no text part: %+v", resp.Content)
	}
	if text.Text != citationsRoutingAnswer {
		t.Errorf("text = %q, want %q", text.Text, citationsRoutingAnswer)
	}
	if want := citationsRoutingWant(); !reflect.DeepEqual(text.Annotations, want) {
		t.Errorf("annotations = %+v, want %+v", text.Annotations, want)
	}
}

func TestExecuteStream_TextBlockStopCarriesSourceCitations(t *testing.T) {
	e := roundTripExecutor(&citationProvider{}, citationsRoutingEmulator())
	ch, cancel, _, err := e.ExecuteStream(context.Background(), []routing.ChainEntry{{ProviderID: "citation"}}, citationsRoutingRequest(true))
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	defer cancel()

	var got []ir.Annotation
	for ev := range ch {
		if ev.Type == ir.BlockStop && len(ev.Annotations) > 0 {
			got = append(got, ev.Annotations...)
		}
	}
	if want := citationsRoutingWant(); !reflect.DeepEqual(got, want) {
		t.Errorf("stream BlockStop annotations = %+v, want %+v", got, want)
	}
}
