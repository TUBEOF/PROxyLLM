package ir

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ServerToolResultPayload renders the result block the MODEL reads when an
// emulated server-tool call is answered: the documented wire schema
// (tool_use_id, then the search array or the fetch object), html-escape free
// — a URL's & must ride verbatim. Error results keep the {"error_code":...}
// shape.
//
// The emulation rounds, the re-dispatch history and the recorded child
// payload all carry this one form; the model never reads Go field names,
// which told it nothing and invited URL rewrites.
func ServerToolResultPayload(call ToolCallPart, res ServerToolResultPart) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "")
	if res.IsError {
		_ = enc.Encode(map[string]string{"error_code": res.ErrorCode})
		return strings.TrimSpace(buf.String())
	}
	if res.ToolName == "web_search" {
		items := res.Search
		if items == nil {
			items = []WebSearchResultItem{}
		}
		wire := struct {
			ToolUseID string           `json:"tool_use_id"`
			Content   []wireSearchItem `json:"content"`
		}{ToolUseID: call.ID, Content: make([]wireSearchItem, 0, len(items))}
		for _, it := range items {
			wire.Content = append(wire.Content, wireSearchItem{
				URL: it.URL, Title: it.Title, PageAge: it.PageAge, Content: it.Snippet,
			})
		}
		_ = enc.Encode(wire)
		return strings.TrimSpace(buf.String())
	}
	// web_fetch: the single result object (the wire asymmetry).
	fetch := struct {
		ToolUseID string        `json:"tool_use_id"`
		Content   wireFetchBody `json:"content"`
	}{ToolUseID: call.ID}
	if res.Fetch != nil {
		fetch.Content = wireFetchBody{
			URL:       res.Fetch.URL,
			Title:     res.Fetch.Title,
			Source:    mapSource(res.Fetch.Source),
			MediaType: mapMediaType(res.Fetch.MediaType),
			Data:      res.Fetch.Data,
		}
	}
	_ = enc.Encode(fetch)
	return strings.TrimSpace(buf.String())
}

// wireSearchItem is one content array entry of the model-facing
// web_search result (the documented url/title/page_age block). Content is the
// backend snippet — model-facing only; the client wire has no such field.
type wireSearchItem struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	PageAge string `json:"page_age,omitempty"`
	Content string `json:"content,omitempty"`
}

// wireFetchBody is the model-facing web_fetch document object (the
// documented source/media_type/text block, the document-block semantics).
type wireFetchBody struct {
	URL       string `json:"url,omitempty"`
	Title     string `json:"title,omitempty"`
	Source    string `json:"source,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

// mapSource/mapMediaType translate the IR's field spellings onto the
// documented wire values ("text" → "text", "text/plain" → "text/plain").
func mapSource(s string) string {
	if s == "" {
		return "text"
	}
	return s
}

func mapMediaType(mt string) string {
	if mt == "" {
		return "text/plain"
	}
	return mt
}
