package httpapi

// Citations for the web sources the proxy itself answered: when an emulated
// web search or fetch returns a source whose address appears in the answer's
// text, the Responses wire carries a url_citation annotation at that
// character span — response.output_text.annotation.added on the stream, and
// the output_text part's annotations array in the document response
// (streaming-events reference and openai-openapi 2.3.0 UrlCitationBody,
// accessed 2026-12-15).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// citationEmulator stands in for the web-tool account: one search result whose
// address the model quotes in its answer.
type citationEmulator struct{}

func (citationEmulator) Search(context.Context, string, ir.ServerToolConfig) ([]ir.WebSearchResultItem, error) {
	return []ir.WebSearchResultItem{{URL: "https://example.com/page", Title: "Example Page"}}, nil
}

func (citationEmulator) Fetch(context.Context, string, ir.ServerToolConfig) (*ir.WebFetchContent, error) {
	return nil, errors.New("no fetch in this test")
}

// citationsRequest asks for a web search through the built-in server tool.
const citationsRequest = `{
  "model": "ollama-cloud/m",
  "input": "search the web for go",
  "stream": false,
  "tools": [{"type": "web_search"}]
}`

// The answer text and the position of the cited address inside it. K08's
// source annotation offsets are character offsets, end exclusive.
const (
	citationsAnswerText  = "The answer is at https://example.com/page."
	citationsAnswerStart = 17
	citationsAnswerEnd   = 41
)

const citationsSearchCallJSON = `{"id":"r1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_s1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`

const citationsAnswerJSON = `{"id":"r2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"The answer is at https://example.com/page."},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":9,"total_tokens":17}}`

const citationsSearchCallSSE = `data: {"id":"r1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[{"index":0,"id":"call_s1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"go\"}"}}]},"finish_reason":null}]}

data: {"id":"r1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}

data: [DONE]
`

const citationsAnswerSSE = `data: {"id":"r2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"The answer is at "},"finish_reason":null}]}

data: {"id":"r2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"https://example.com/page."},"finish_reason":null}]}

data: {"id":"r2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":9,"total_tokens":17}}

data: [DONE]
`

// citationJSON is one UrlCitationBody entry of an output_text part's
// annotations array.
type citationJSON struct {
	Type       string `json:"type"`
	URL        string `json:"url"`
	Title      string `json:"title"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
}

// citationMessageItem is a message item of a Responses document as this test
// needs to read it.
type citationMessageItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Content []struct {
		Type        string         `json:"type"`
		Text        string         `json:"text"`
		Annotations []citationJSON `json:"annotations"`
	} `json:"content"`
}

// TestResponses_EmulatedSearchAddsCitations: an emulated web search answers
// the model, the model quotes the result's address, and the client's wire
// carries the citation at the exact character span — on the stream between
// output_text.done and content_part.done, and in the document response's
// output_text part.
func TestResponses_EmulatedSearchAddsCitations(t *testing.T) {
	t.Run("stream", func(t *testing.T) {
		e := newAliasWebToolEnv(t)
		e.exec.SetEmulator(citationEmulator{})
		e.mock.Enqueue(mockSSE(t, citationsSearchCallSSE), mockSSE(t, citationsAnswerSSE))

		req := strings.Replace(citationsRequest, `"stream": false`, `"stream": true`, 1)
		status, body := e.postStream(t, "/v1/responses", req)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", status, body)
		}

		events := parseSSEEvents(body)
		var (
			messageItemID  string
			outputIndex    int
			doneAt         = -1
			annotationAt   = -1
			partDoneAt     = -1
			annotation     *citationJSON
			annotationIdx  *int
			snapshot       []citationJSON
			snapshotText   string
			annotationSeen bool
		)
		for i, ev := range events {
			var seq struct {
				SequenceNumber int `json:"sequence_number"`
			}
			if err := json.Unmarshal([]byte(ev.data), &seq); err != nil {
				t.Fatalf("event %s data not JSON: %v (%s)", ev.name, err, ev.data)
			}
			if seq.SequenceNumber != i {
				t.Errorf("event %s sequence_number = %d, want %d (the series must be gap-free)", ev.name, seq.SequenceNumber, i)
			}
			switch ev.name {
			case "response.output_item.added":
				var d struct {
					OutputIndex int `json:"output_index"`
					Item        struct {
						ID   string `json:"id"`
						Type string `json:"type"`
					} `json:"item"`
				}
				if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
					t.Fatalf("output_item.added data not JSON: %v", err)
				}
				if d.Item.Type == "message" {
					messageItemID = d.Item.ID
					outputIndex = d.OutputIndex
				}
			case "response.output_text.done":
				doneAt = i
			case "response.output_text.annotation.added":
				annotationAt = i
				var d struct {
					ItemID          string        `json:"item_id"`
					OutputIndex     int           `json:"output_index"`
					ContentIndex    int           `json:"content_index"`
					AnnotationIndex *int          `json:"annotation_index"`
					Annotation      *citationJSON `json:"annotation"`
				}
				if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
					t.Fatalf("annotation.added data not JSON: %v", err)
				}
				if messageItemID == "" {
					t.Fatalf("annotation.added arrived before the message item: %s", ev.data)
				}
				if d.ItemID != messageItemID || d.OutputIndex != outputIndex || d.ContentIndex != 0 {
					t.Errorf("annotation.added addressing = %q/%d/%d, want %q/%d/0",
						d.ItemID, d.OutputIndex, d.ContentIndex, messageItemID, outputIndex)
				}
				annotation = d.Annotation
				annotationIdx = d.AnnotationIndex
				annotationSeen = true
			case "response.content_part.done":
				partDoneAt = i
			case "response.completed":
				var d struct {
					Response struct {
						Output []citationMessageItem `json:"output"`
					} `json:"response"`
				}
				if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
					t.Fatalf("response.completed data not JSON: %v", err)
				}
				for _, item := range d.Response.Output {
					if item.ID != messageItemID {
						continue
					}
					if len(item.Content) != 1 {
						t.Fatalf("completed message content = %+v, want one output_text part", item.Content)
					}
					snapshotText = item.Content[0].Text
					snapshot = item.Content[0].Annotations
				}
			}
		}

		if !annotationSeen {
			t.Fatalf("stream carries no annotation.added event: %s", body)
		}
		if doneAt < 0 || doneAt >= annotationAt || annotationAt >= partDoneAt {
			t.Errorf("event order: output_text.done=%d annotation.added=%d content_part.done=%d, "+
				"want done < annotation(s) < part done", doneAt, annotationAt, partDoneAt)
		}
		if annotationIdx == nil || *annotationIdx != 0 {
			t.Errorf("annotation_index = %v, want 0", annotationIdx)
		}
		want := citationJSON{
			Type:       "url_citation",
			URL:        "https://example.com/page",
			Title:      "Example Page",
			StartIndex: citationsAnswerStart,
			EndIndex:   citationsAnswerEnd,
		}
		if annotation == nil || *annotation != want {
			t.Errorf("annotation = %+v, want %+v", annotation, want)
		}
		if snapshotText != citationsAnswerText {
			t.Errorf("completed snapshot text = %q, want %q", snapshotText, citationsAnswerText)
		}
		if len(snapshot) != 1 || snapshot[0] != want {
			t.Errorf("completed snapshot annotations = %+v, want [%+v]", snapshot, want)
		}
	})

	t.Run("document", func(t *testing.T) {
		e := newAliasWebToolEnv(t)
		e.exec.SetEmulator(citationEmulator{})
		e.mock.Enqueue(mockJSON(t, http.StatusOK, citationsSearchCallJSON), mockJSON(t, http.StatusOK, citationsAnswerJSON))

		status, body := e.post(t, "/v1/responses", citationsRequest)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", status, body)
		}
		var doc struct {
			Output []citationMessageItem `json:"output"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatalf("response not JSON: %v (%s)", err, body)
		}
		var message *citationMessageItem
		for i := range doc.Output {
			if doc.Output[i].Type == "message" {
				message = &doc.Output[i]
			}
		}
		if message == nil || len(message.Content) != 1 {
			t.Fatalf("document output = %+v, want one message item with one content part", doc.Output)
		}
		if message.Content[0].Text != citationsAnswerText {
			t.Errorf("output_text = %q, want %q", message.Content[0].Text, citationsAnswerText)
		}
		want := citationJSON{
			Type:       "url_citation",
			URL:        "https://example.com/page",
			Title:      "Example Page",
			StartIndex: citationsAnswerStart,
			EndIndex:   citationsAnswerEnd,
		}
		if len(message.Content[0].Annotations) != 1 || message.Content[0].Annotations[0] != want {
			t.Errorf("document annotations = %+v, want [%+v]", message.Content[0].Annotations, want)
		}
	})
}
