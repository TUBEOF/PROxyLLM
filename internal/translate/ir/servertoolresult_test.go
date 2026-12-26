package ir

import "testing"

// The model-facing result is the documented wire schema, not Go field names:
// tool_use_id plus the search array or the fetch object. A URL's & rides
// verbatim (html-escape free), an empty search stays an empty array, and an
// error is the {"error_code"} shape.
func TestServerToolResultPayload(t *testing.T) {
	call := ToolCallPart{ID: "srvtoolu_1", Name: "web_search"}

	tests := []struct {
		name string
		res  ServerToolResultPart
		want string
	}{
		{
			name: "search keeps url, title, page age and snippet",
			res: ServerToolResultPart{ToolName: "web_search", Search: []WebSearchResultItem{
				{URL: "https://example.com/a?x=1&y=2", Title: "A", PageAge: "2026-12-01", Snippet: "excerpt"},
			}},
			want: `{"tool_use_id":"srvtoolu_1","content":[{"url":"https://example.com/a?x=1&y=2","title":"A","page_age":"2026-12-01","content":"excerpt"}]}`,
		},
		{
			name: "empty search is an empty array",
			res:  ServerToolResultPart{ToolName: "web_search"},
			want: `{"tool_use_id":"srvtoolu_1","content":[]}`,
		},
		{
			name: "fetch maps the document defaults",
			res: ServerToolResultPart{ToolName: "web_fetch", Fetch: &WebFetchContent{
				URL: "https://example.com/page", Title: "Page", Data: "text body",
			}},
			want: `{"tool_use_id":"srvtoolu_1","content":{"url":"https://example.com/page","title":"Page","source":"text","media_type":"text/plain","data":"text body"}}`,
		},
		{
			name: "error keeps the error_code shape",
			res:  ServerToolResultPart{IsError: true, ErrorCode: "unavailable"},
			want: `{"error_code":"unavailable"}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ServerToolResultPayload(call, tc.res); got != tc.want {
				t.Errorf("payload = %s, want %s", got, tc.want)
			}
		})
	}
}
