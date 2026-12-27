package streamsim

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type surface int

const (
	surfaceAnthropic surface = iota
	surfaceOpenAIChat
	surfaceOpenAIResponses
	surfaceOllama
)

// wireOps is the per-surface encoder behind the shared scenario runner.
// Block start/stop are no-ops where the wire has no explicit framing.
type wireOps interface {
	open() error
	keepalive() error
	textStart() error
	textDelta(string) error
	textStop() error
	thinkingStart() error
	thinkingDelta(string) error
	thinkingSignature() error
	thinkingStop() error
	toolStart() error
	toolDelta(string) error
	toolStop() error
	finish(stop string) error
	streamError(string) error
	malformed() error
}

func newWireOps(sess *session) wireOps {
	switch sess.surface {
	case surfaceAnthropic:
		return &anthropicOps{sess: sess}
	case surfaceOpenAIChat:
		return &chatOps{sess: sess, id: "chatcmpl-sim0001", created: sess.start.Unix()}
	case surfaceOpenAIResponses:
		return &responsesOps{
			sess:      sess,
			id:        "resp_sim0001",
			created:   sess.start.Unix(),
			completed: []any{},
		}
	default:
		return &ollamaOps{sess: sess}
	}
}

// ---- Anthropic Messages SSE ----

type anthropicOps struct {
	sess      *session
	nextIndex int
	curIndex  int
}

func (o *anthropicOps) emit(event, kind string, payload map[string]any) error {
	payload["type"] = event
	return o.sess.writeFrame(kind, "event: "+event+"\ndata: "+jsonString(payload)+"\n\n")
}

func (o *anthropicOps) open() error {
	return o.emit("message_start", "open", map[string]any{
		"message": map[string]any{
			"id":            "msg_sim0001",
			"type":          "message",
			"role":          "assistant",
			"model":         o.sess.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":                25,
				"output_tokens":               1,
				"cache_creation_input_tokens": 0,
				"cache_read_input_tokens":     0,
			},
		},
	})
}

func (o *anthropicOps) keepalive() error {
	return o.sess.writeFrame("keepalive", "event: ping\ndata: "+jsonString(map[string]any{"type": "ping"})+"\n\n")
}

func (o *anthropicOps) startBlock(block map[string]any) error {
	o.curIndex = o.nextIndex
	o.nextIndex++
	return o.emit("content_block_start", "block_start", map[string]any{
		"index":         o.curIndex,
		"content_block": block,
	})
}

func (o *anthropicOps) delta(kind string, delta map[string]any) error {
	return o.emit("content_block_delta", kind, map[string]any{
		"index": o.curIndex,
		"delta": delta,
	})
}

func (o *anthropicOps) textStart() error {
	return o.startBlock(map[string]any{"type": "text", "text": ""})
}

func (o *anthropicOps) textDelta(s string) error {
	return o.delta("text", map[string]any{"type": "text_delta", "text": s})
}

func (o *anthropicOps) textStop() error {
	return o.emit("content_block_stop", "block_stop", map[string]any{"index": o.curIndex})
}

func (o *anthropicOps) thinkingStart() error {
	return o.startBlock(map[string]any{"type": "thinking", "thinking": ""})
}

func (o *anthropicOps) thinkingDelta(s string) error {
	return o.delta("thinking", map[string]any{"type": "thinking_delta", "thinking": s})
}

func (o *anthropicOps) thinkingSignature() error {
	return o.delta("signature", map[string]any{
		"type":      "signature_delta",
		"signature": "c2ltLXNpZ25hdHVyZQ==",
	})
}

func (o *anthropicOps) thinkingStop() error {
	return o.emit("content_block_stop", "block_stop", map[string]any{"index": o.curIndex})
}

func (o *anthropicOps) toolStart() error {
	return o.startBlock(map[string]any{
		"type":  "tool_use",
		"id":    "toolu_01A09q90qw90lq917wa35011",
		"name":  "get_weather",
		"input": map[string]any{},
	})
}

func (o *anthropicOps) toolDelta(s string) error {
	return o.delta("tool", map[string]any{"type": "input_json_delta", "partial_json": s})
}

func (o *anthropicOps) toolStop() error {
	return o.emit("content_block_stop", "block_stop", map[string]any{"index": o.curIndex})
}

func (o *anthropicOps) finish(stop string) error {
	reason := "end_turn"
	switch stop {
	case stopToolCalls:
		reason = "tool_use"
	case stopLength:
		reason = "max_tokens"
	}
	if err := o.emit("message_delta", "finish", map[string]any{
		"delta": map[string]any{
			"stop_reason":   reason,
			"stop_sequence": nil,
		},
		"usage": map[string]any{
			"output_tokens":               128,
			"input_tokens":                25,
			"cache_creation_input_tokens": 0,
			"cache_read_input_tokens":     0,
		},
	}); err != nil {
		return err
	}
	return o.emit("message_stop", "done", map[string]any{})
}

func (o *anthropicOps) streamError(msg string) error {
	payload := map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "overloaded_error",
			"message": msg,
		},
	}
	return o.sess.writeFrame("error", "event: error\ndata: "+jsonString(payload)+"\n\n")
}

func (o *anthropicOps) malformed() error {
	frame := `event: content_block_delta` + "\n" +
		`data: {"type":"content_block_delta","index":0,"delta":` + "\n\n"
	return o.sess.writeFrame("malformed", frame)
}

// ---- OpenAI Chat Completions SSE ----

type chatOps struct {
	sess      *session
	id        string
	created   int64
	toolIndex int
}

func (o *chatOps) emitChunk(kind string, payload map[string]any) error {
	payload["id"] = o.id
	payload["object"] = "chat.completion.chunk"
	payload["created"] = o.created
	payload["model"] = o.sess.model
	return o.sess.writeFrame(kind, "data: "+jsonString(payload)+"\n\n")
}

func (o *chatOps) open() error {
	return o.emitChunk("open", map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"role": "assistant", "content": ""},
			"finish_reason": nil,
		}},
	})
}

func (o *chatOps) keepalive() error {
	return o.sess.writeFrame("keepalive", ": keepalive\n\n")
}

func (o *chatOps) textStart() error { return nil }

func (o *chatOps) textDelta(s string) error {
	return o.emitChunk("text", map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"content": s},
			"finish_reason": nil,
		}},
	})
}

func (o *chatOps) textStop() error { return nil }

func (o *chatOps) thinkingStart() error { return nil }

func (o *chatOps) thinkingDelta(s string) error {
	// delta.reasoning is the OpenAI-compatible reasoning field pinned by the
	// golden chat-stream-reasoning fixture (ollama.com/v1 shape).
	return o.emitChunk("thinking", map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{"reasoning": s},
			"finish_reason": nil,
		}},
	})
}

func (o *chatOps) thinkingSignature() error { return nil }
func (o *chatOps) thinkingStop() error      { return nil }

func (o *chatOps) toolStart() error {
	o.toolIndex = 0
	return o.emitChunk("tool", map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0,
					"id":    "call_abc123",
					"type":  "function",
					"function": map[string]any{
						"name":      "get_weather",
						"arguments": "",
					},
				}},
			},
			"finish_reason": nil,
		}},
	})
}

func (o *chatOps) toolDelta(s string) error {
	return o.emitChunk("tool", map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": o.toolIndex,
					"function": map[string]any{
						"arguments": s,
					},
				}},
			},
			"finish_reason": nil,
		}},
	})
}

func (o *chatOps) toolStop() error { return nil }

func (o *chatOps) finish(stop string) error {
	reason := "stop"
	switch stop {
	case stopToolCalls:
		reason = "tool_calls"
	case stopLength:
		reason = "length"
	}
	if err := o.emitChunk("finish", map[string]any{
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": reason,
		}},
	}); err != nil {
		return err
	}
	if o.sess.includeUsage {
		// The usage chunk carries an empty choices array per the streaming
		// reference; it precedes the [DONE] sentinel.
		if err := o.emitChunk("usage", map[string]any{
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     1250,
				"completion_tokens": 128,
				"total_tokens":      1378,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 0,
				},
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": 0,
				},
			},
		}); err != nil {
			return err
		}
	}
	return o.sess.writeFrame("done", "data: [DONE]\n\n")
}

func (o *chatOps) streamError(string) error {
	// Chat Completions documents no in-band mid-stream error frame; the
	// documented observable failure is an interrupted stream (no final usage
	// chunk, no [DONE]), so abort the connection mid-stream.
	return errTruncate
}

func (o *chatOps) malformed() error {
	frame := fmt.Sprintf(`data: {"id":%q,"object":"chat.completion.chunk","created":%d,"model":%q,"choices":[{"index":0,"delta":{"content":`,
		o.id, o.created, o.sess.model) + "\n\n"
	return o.sess.writeFrame("malformed", frame)
}

// ---- OpenAI Responses SSE ----

type responsesOps struct {
	sess      *session
	id        string
	created   int64
	seq       int
	nextOut   int
	openID    string
	openIndex int
	openCall  string
	openName  string
	openText  strings.Builder
	completed []any
}

func (o *responsesOps) emit(name string, payload map[string]any) error {
	payload["type"] = name
	payload["sequence_number"] = o.seq
	o.seq++
	return o.sess.writeFrame(kindForResponsesEvent(name), "event: "+name+"\ndata: "+jsonString(payload)+"\n\n")
}

func kindForResponsesEvent(name string) string {
	switch name {
	case "response.created", "response.in_progress":
		return "open"
	case "response.output_item.added", "response.content_part.added",
		"response.reasoning_summary_part.added":
		return "block_start"
	case "response.output_text.delta":
		return "text"
	case "response.reasoning_summary_text.delta":
		return "thinking"
	case "response.function_call_arguments.delta":
		return "tool"
	case "response.output_item.done", "response.content_part.done",
		"response.output_text.done", "response.function_call_arguments.done",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
		return "block_stop"
	case "response.completed", "response.incomplete":
		return "finish"
	default:
		return name
	}
}

func (o *responsesOps) snapshot(status string, usage any, incomplete any, output []any) map[string]any {
	return map[string]any{
		"id":                   o.id,
		"object":               "response",
		"created_at":           o.created,
		"status":               status,
		"error":                nil,
		"incomplete_details":   incomplete,
		"instructions":         nil,
		"max_output_tokens":    nil,
		"access_programs":      nil,
		"model":                o.sess.model,
		"output":               output,
		"parallel_tool_calls":  true,
		"previous_response_id": nil,
		"reasoning":            map[string]any{"effort": nil, "summary": nil},
		"store":                false,
		"temperature":          1.0,
		"text":                 map[string]any{"format": map[string]any{"type": "text"}},
		"tool_choice":          "auto",
		"tools":                []any{},
		"top_p":                1.0,
		"truncation":           "disabled",
		"usage":                usage,
		"user":                 nil,
		"metadata":             map[string]any{},
	}
}

func (o *responsesOps) open() error {
	snap := o.snapshot("in_progress", nil, nil, []any{})
	if err := o.emit("response.created", map[string]any{"response": snap}); err != nil {
		return err
	}
	return o.emit("response.in_progress", map[string]any{
		"response": o.snapshot("in_progress", nil, nil, []any{}),
	})
}

func (o *responsesOps) keepalive() error {
	return o.sess.writeFrame("keepalive", ": keepalive\n\n")
}

func outputTextPart(text string) map[string]any {
	return map[string]any{
		"type":        "output_text",
		"text":        text,
		"annotations": []any{},
		"logprobs":    []any{},
	}
}

func (o *responsesOps) beginItem() {
	o.openIndex = o.nextOut
	o.nextOut++
	o.openText.Reset()
}

func (o *responsesOps) textStart() error {
	o.beginItem()
	o.openID = fmt.Sprintf("msg_sim_%d", o.openIndex)
	if err := o.emit("response.output_item.added", map[string]any{
		"output_index": o.openIndex,
		"item": map[string]any{
			"id":      o.openID,
			"type":    "message",
			"status":  "in_progress",
			"role":    "assistant",
			"content": []any{},
		},
	}); err != nil {
		return err
	}
	return o.emit("response.content_part.added", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"content_index": 0,
		"part":          outputTextPart(""),
	})
}

func (o *responsesOps) textDelta(s string) error {
	o.openText.WriteString(s)
	return o.emit("response.output_text.delta", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"content_index": 0,
		"delta":         s,
		"logprobs":      []any{},
	})
}

func (o *responsesOps) textStop() error {
	text := o.openText.String()
	if err := o.emit("response.output_text.done", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"content_index": 0,
		"text":          text,
		"logprobs":      []any{},
	}); err != nil {
		return err
	}
	part := outputTextPart(text)
	if err := o.emit("response.content_part.done", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"content_index": 0,
		"part":          part,
	}); err != nil {
		return err
	}
	item := map[string]any{
		"id":      o.openID,
		"type":    "message",
		"status":  "completed",
		"role":    "assistant",
		"content": []any{part},
	}
	if err := o.emit("response.output_item.done", map[string]any{
		"output_index": o.openIndex,
		"item":         item,
	}); err != nil {
		return err
	}
	o.completed = append(o.completed, item)
	return nil
}

func (o *responsesOps) thinkingStart() error {
	o.beginItem()
	o.openID = fmt.Sprintf("rs_sim_%d", o.openIndex)
	if err := o.emit("response.output_item.added", map[string]any{
		"output_index": o.openIndex,
		"item": map[string]any{
			"id":      o.openID,
			"type":    "reasoning",
			"status":  "in_progress",
			"summary": []any{},
		},
	}); err != nil {
		return err
	}
	return o.emit("response.reasoning_summary_part.added", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"summary_index": 0,
		"part":          map[string]any{"type": "summary_text", "text": ""},
	})
}

func (o *responsesOps) thinkingDelta(s string) error {
	o.openText.WriteString(s)
	return o.emit("response.reasoning_summary_text.delta", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"summary_index": 0,
		"delta":         s,
	})
}

func (o *responsesOps) thinkingSignature() error { return nil }

func (o *responsesOps) thinkingStop() error {
	text := o.openText.String()
	if err := o.emit("response.reasoning_summary_text.done", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"summary_index": 0,
		"text":          text,
	}); err != nil {
		return err
	}
	if err := o.emit("response.reasoning_summary_part.done", map[string]any{
		"item_id":       o.openID,
		"output_index":  o.openIndex,
		"summary_index": 0,
		"part":          map[string]any{"type": "summary_text", "text": text},
	}); err != nil {
		return err
	}
	summary := []any{}
	if text != "" {
		summary = append(summary, map[string]any{"type": "summary_text", "text": text})
	}
	item := map[string]any{
		"id":      o.openID,
		"type":    "reasoning",
		"status":  "completed",
		"summary": summary,
	}
	if err := o.emit("response.output_item.done", map[string]any{
		"output_index": o.openIndex,
		"item":         item,
	}); err != nil {
		return err
	}
	o.completed = append(o.completed, item)
	return nil
}

func (o *responsesOps) toolStart() error {
	o.beginItem()
	o.openID = fmt.Sprintf("fc_sim_%d", o.openIndex)
	o.openCall = "call_abc123"
	o.openName = "get_weather"
	return o.emit("response.output_item.added", map[string]any{
		"output_index": o.openIndex,
		"item": map[string]any{
			"id":        o.openID,
			"type":      "function_call",
			"status":    "in_progress",
			"call_id":   o.openCall,
			"name":      o.openName,
			"arguments": "",
		},
	})
}

func (o *responsesOps) toolDelta(s string) error {
	o.openText.WriteString(s)
	return o.emit("response.function_call_arguments.delta", map[string]any{
		"item_id":      o.openID,
		"output_index": o.openIndex,
		"delta":        s,
	})
}

func (o *responsesOps) toolStop() error {
	args := o.openText.String()
	if err := o.emit("response.function_call_arguments.done", map[string]any{
		"item_id":      o.openID,
		"output_index": o.openIndex,
		"arguments":    args,
	}); err != nil {
		return err
	}
	item := map[string]any{
		"id":        o.openID,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   o.openCall,
		"name":      o.openName,
		"arguments": args,
	}
	if err := o.emit("response.output_item.done", map[string]any{
		"output_index": o.openIndex,
		"item":         item,
	}); err != nil {
		return err
	}
	o.completed = append(o.completed, item)
	return nil
}

func (o *responsesOps) finish(stop string) error {
	usage := map[string]any{
		"input_tokens": 37,
		"input_tokens_details": map[string]any{
			"cached_tokens":      0,
			"cache_write_tokens": 0,
		},
		"output_tokens": 11,
		"output_tokens_details": map[string]any{
			"reasoning_tokens": 0,
		},
		"total_tokens": 48,
	}
	if stop == stopLength {
		return o.emit("response.incomplete", map[string]any{
			"response": o.snapshot("incomplete", usage, map[string]any{"reason": "max_output_tokens"}, o.completed),
		})
	}
	return o.emit("response.completed", map[string]any{
		"response": o.snapshot("completed", usage, nil, o.completed),
	})
}

func (o *responsesOps) streamError(msg string) error {
	return o.emit("error", map[string]any{
		"code":    "server_error",
		"message": msg,
		"param":   nil,
	})
}

func (o *responsesOps) malformed() error {
	frame := `event: response.output_text.delta` + "\n" +
		`data: {"type":"response.output_text.delta","delta":` + "\n\n"
	return o.sess.writeFrame("malformed", frame)
}

// ---- Ollama /api/chat NDJSON ----

type ollamaOps struct {
	sess     *session
	toolArgs strings.Builder
	toolName string
}

func (o *ollamaOps) line(kind string, message map[string]any) error {
	obj := map[string]any{
		"model":      o.sess.model,
		"created_at": time.Now().UTC().Format(time.RFC3339Nano),
		"message":    message,
		"done":       false,
	}
	return o.sess.writeFrame(kind, jsonString(obj)+"\n")
}

func (o *ollamaOps) open() error {
	return o.line("open", map[string]any{"role": "assistant", "content": ""})
}

func (o *ollamaOps) keepalive() error {
	// Ollama defines no keepalive event; an empty-content assistant chunk is
	// the golden fixture's valid opening shape and stays valid NDJSON.
	return o.line("keepalive", map[string]any{"role": "assistant", "content": ""})
}

func (o *ollamaOps) textStart() error { return nil }

func (o *ollamaOps) textDelta(s string) error {
	return o.line("text", map[string]any{"role": "assistant", "content": s})
}

func (o *ollamaOps) textStop() error { return nil }

func (o *ollamaOps) thinkingStart() error { return nil }

func (o *ollamaOps) thinkingDelta(s string) error {
	return o.line("thinking", map[string]any{"role": "assistant", "thinking": s})
}

func (o *ollamaOps) thinkingSignature() error { return nil }
func (o *ollamaOps) thinkingStop() error      { return nil }

func (o *ollamaOps) toolStart() error {
	o.toolName = "get_weather"
	o.toolArgs.Reset()
	return nil
}

func (o *ollamaOps) toolDelta(s string) error {
	o.toolArgs.WriteString(s)
	return nil
}

func (o *ollamaOps) toolStop() error {
	args := o.toolArgs.String()
	if !json.Valid([]byte(args)) {
		return o.sess.writeFrame("tool", jsonString(map[string]any{
			"model":      o.sess.model,
			"created_at": time.Now().UTC().Format(time.RFC3339Nano),
			"message": map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{map[string]any{
					"function": map[string]any{
						"name":      o.toolName,
						"arguments": args,
					},
				}},
			},
			"done": false,
		})+"\n")
	}
	return o.line("tool", map[string]any{
		"role":    "assistant",
		"content": "",
		"tool_calls": []any{map[string]any{
			"function": map[string]any{
				"name":      o.toolName,
				"arguments": json.RawMessage(args),
			},
		}},
	})
}

func (o *ollamaOps) finish(stop string) error {
	reason := "stop"
	switch stop {
	case stopToolCalls:
		reason = "tool_calls"
	case stopLength:
		reason = "length"
	}
	elapsed := time.Since(o.sess.start).Nanoseconds()
	obj := map[string]any{
		"model":                    o.sess.model,
		"created_at":               time.Now().UTC().Format(time.RFC3339Nano),
		"message":                  map[string]any{"role": "assistant", "content": ""},
		"done":                     true,
		"done_reason":              reason,
		"total_duration":           elapsed,
		"load_duration":            0,
		"prompt_eval_count":        26,
		"prompt_eval_cached_count": 0,
		"prompt_eval_duration":     0,
		"eval_count":               128,
		"eval_duration":            elapsed,
	}
	return o.sess.writeFrame("finish", jsonString(obj)+"\n")
}

func (o *ollamaOps) streamError(msg string) error {
	return o.sess.writeFrame("error", jsonString(map[string]any{"error": msg})+"\n")
}

func (o *ollamaOps) malformed() error {
	frame := fmt.Sprintf(`{"model":%q,"message":{`, o.sess.model) + "\n"
	return o.sess.writeFrame("malformed", frame)
}
