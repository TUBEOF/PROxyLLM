package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/testutil/mockprovider"
)

// The request row records the answer's block sequence: features.blocks
// counts the thinking and text blocks the response had. This is what the
// "thought, no output, thought" reports read off first.
func TestStreamBlocks_FeatureRecordRow(t *testing.T) {
	e := newClaudeEnv(t)
	frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"first trace\"}}]}\n\n" +
		"data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"}}]}\n\n" +
		"data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"x\",\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
		"data: [DONE]\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))

	// The request must ask for thinking — a thinking block for a client that
	// asked for none is dropped by the response-thinking filter and then
	// honestly records as absent.
	base := claudeStreamReq(t)
	req := strings.Replace(base, `"stream": true`,
		`"stream": true, "thinking": {"type": "enabled", "budget_tokens": 2048}`, 1)
	status, body := e.postStream(t, "/v1/messages", req)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}

	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	var features struct {
		Blocks *struct {
			Thinking int `json:"thinking"`
			Text     int `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(logs[0].Features, &features); err != nil {
		t.Fatalf("features not JSON: %v (%s)", err, logs[0].Features)
	}
	if features.Blocks == nil {
		t.Fatalf("features.blocks missing: %s", logs[0].Features)
	}
	if features.Blocks.Thinking != 1 || features.Blocks.Text != 1 {
		t.Errorf("features.blocks = thinking:%d text:%d, want thinking:1 text:1", features.Blocks.Thinking, features.Blocks.Text)
	}
}

// Plan measurement case 3 (thinking, end-of-answer, thinking again): the row
// counts TWO thinking traces — the fragments the model wrote around its
// terminal marker — even where the client surface merges them into one block.
func TestStreamBlocks_PostFinishTraceCountsTwo(t *testing.T) {
	e := newClaudeEnv(t)
	frames := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"first\"}}]}\n\n" +
		"data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-5\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"second\"}}]}\n\n" +
		"data: [DONE]\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))

	req := strings.Replace(claudeStreamReq(t), `"stream": true`,
		`"stream": true, "thinking": {"type": "enabled", "budget_tokens": 2048}`, 1)
	status, body := e.postStream(t, "/v1/messages", req)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	var features struct {
		Blocks *struct {
			Thinking int `json:"thinking"`
			Text     int `json:"text"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(logs[0].Features, &features); err != nil {
		t.Fatalf("features not JSON: %v (%s)", err, logs[0].Features)
	}
	if features.Blocks == nil || features.Blocks.Thinking != 2 || features.Blocks.Text != 0 {
		t.Errorf("features.blocks = %s, want thinking:2 text:0", logs[0].Features)
	}
}

// A request with no streamed blocks at all records no blocks field.
func TestStreamBlocks_NoBlocksNoField(t *testing.T) {
	e := newClaudeEnv(t)
	frames := "data: {\"error\":{\"message\":\"no content came\",\"type\":\"server_error\"}}\n\n"
	e.mock.Enqueue(mockprovider.NewScript().SSEFrames(frames))

	status, body := e.postStream(t, "/v1/messages", claudeStreamReq(t))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", status, body)
	}
	logs := e.requestLogs(t)
	if len(logs) != 1 {
		t.Fatalf("request rows = %d, want 1", len(logs))
	}
	if strings.Contains(string(logs[0].Features), "blocks") {
		t.Errorf("features carries blocks without streamed blocks: %s", logs[0].Features)
	}
}
