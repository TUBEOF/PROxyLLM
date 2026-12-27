package streamsim

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

var streamSurfaces = []struct {
	name string
	path string
}{
	{"anthropic", "/v1/messages"},
	{"openai-chat", "/v1/chat/completions"},
	{"openai-responses", "/v1/responses"},
	{"ollama", "/api/chat"},
}

func modelFor(path, scenario string) string {
	switch path {
	case "/v1/messages":
		return "claude-sonnet-5/" + scenario
	case "/v1/chat/completions", "/v1/responses":
		return "gpt-5/" + scenario
	default:
		return "llama3.3/" + scenario
	}
}

func TestShortAnswerOrderingAndTerminalEvents(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioShort)
			extra := map[string]any(nil)
			if sf.path == "/v1/chat/completions" {
				extra = map[string]any{"stream_options": map[string]any{"include_usage": true}}
			}
			resp, raw := sim.post(sf.path, model, extra, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, raw)
			}
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v\n%s", err, raw)
			}
			switch sf.path {
			case "/v1/messages":
				if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
					t.Errorf("Content-Type = %q, want text/event-stream", ct)
				}
				events := dataEvents(decodeSSE(t, raw))
				want := []string{
					"message_start", "content_block_start", "content_block_delta",
					"content_block_delta", "content_block_stop", "message_delta", "message_stop",
				}
				if got := eventNames(events); strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("events = %v, want %v", got, want)
				}
				msg := objAt(t, events[0].Obj, "message")
				if strAt(t, msg, "type") != "message" || strAt(t, msg, "role") != "assistant" || strAt(t, msg, "model") != model {
					t.Errorf("message_start message = %#v", msg)
				}
				block := objAt(t, events[1].Obj, "content_block")
				if strAt(t, block, "type") != "text" {
					t.Errorf("content_block type = %q", block["type"])
				}
				var text strings.Builder
				for _, ev := range events {
					if ev.Name != "content_block_delta" {
						continue
					}
					delta := objAt(t, ev.Obj, "delta")
					if strAt(t, delta, "type") != "text_delta" {
						t.Errorf("delta type = %q, want text_delta", delta["type"])
					}
					text.WriteString(strAt(t, delta, "text"))
				}
				if text.String() != "Hello world" {
					t.Errorf("text = %q, want Hello world", text.String())
				}
				md := objAt(t, events[5].Obj, "delta")
				if strAt(t, md, "stop_reason") != "end_turn" {
					t.Errorf("stop_reason = %q, want end_turn", md["stop_reason"])
				}
				if usage := objAt(t, events[5].Obj, "usage"); numAt(t, usage, "output_tokens") <= 0 {
					t.Errorf("message_delta usage missing output_tokens: %#v", usage)
				}

			case "/v1/chat/completions":
				if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
					t.Errorf("Content-Type = %q, want text/event-stream", ct)
				}
				events := dataEvents(decodeSSE(t, raw))
				if len(events) < 4 {
					t.Fatalf("events = %d, want chunks + usage + [DONE]: %s", len(events), raw)
				}
				if events[len(events)-1].Data != "[DONE]" {
					t.Fatalf("last data = %q, want [DONE]", events[len(events)-1].Data)
				}
				first := events[0].Obj
				if strAt(t, first, "object") != "chat.completion.chunk" || strAt(t, first, "id") == "" || strAt(t, first, "model") != model {
					t.Errorf("first chunk envelope = %#v", first)
				}
				if numAt(t, first, "created") <= 0 {
					t.Errorf("created = %v, want positive", first["created"])
				}
				firstDelta := objAt(t, arrAt(t, first, "choices")[0].(map[string]any), "delta")
				if strAt(t, firstDelta, "role") != "assistant" {
					t.Errorf("first delta role = %q", firstDelta["role"])
				}
				var text strings.Builder
				var finishReason string
				var usage map[string]any
				for _, ev := range events[:len(events)-1] {
					if u, ok := ev.Obj["usage"].(map[string]any); ok {
						usage = u
					}
					choices, _ := ev.Obj["choices"].([]any)
					for _, c := range choices {
						ch := c.(map[string]any)
						if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
							finishReason = fr
						}
						if d, ok := ch["delta"].(map[string]any); ok {
							if s, ok := d["content"].(string); ok {
								text.WriteString(s)
							}
						}
					}
				}
				if text.String() != "Hello world" {
					t.Errorf("text = %q, want Hello world", text.String())
				}
				if finishReason != "stop" {
					t.Errorf("finish_reason = %q, want stop", finishReason)
				}
				if usage == nil {
					t.Fatal("missing usage chunk for stream_options.include_usage")
				}
				if numAt(t, usage, "prompt_tokens") <= 0 || numAt(t, usage, "completion_tokens") <= 0 ||
					numAt(t, usage, "total_tokens") != numAt(t, usage, "prompt_tokens")+numAt(t, usage, "completion_tokens") {
					t.Errorf("usage totals = %#v", usage)
				}
				usageChunk := events[len(events)-2].Obj
				if len(arrAt(t, usageChunk, "choices")) != 0 {
					t.Errorf("usage chunk choices = %#v, want empty array", usageChunk["choices"])
				}

			case "/v1/responses":
				if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
					t.Errorf("Content-Type = %q, want text/event-stream", ct)
				}
				events := dataEvents(decodeSSE(t, raw))
				want := []string{
					"response.created", "response.in_progress", "response.output_item.added",
					"response.content_part.added", "response.output_text.delta",
					"response.output_text.delta", "response.output_text.done",
					"response.content_part.done", "response.output_item.done",
					"response.completed",
				}
				if got := eventNames(events); strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("events = %v, want %v", got, want)
				}
				created := objAt(t, events[0].Obj, "response")
				if strAt(t, created, "object") != "response" || strAt(t, created, "status") != "in_progress" || strAt(t, created, "model") != model {
					t.Errorf("response.created snapshot = %#v", created)
				}
				var text strings.Builder
				for _, ev := range events {
					if ev.Name == "response.output_text.delta" {
						text.WriteString(strAt(t, ev.Obj, "delta"))
					}
				}
				if text.String() != "Hello world" {
					t.Errorf("text = %q, want Hello world", text.String())
				}
				completed := objAt(t, events[len(events)-1].Obj, "response")
				if strAt(t, completed, "status") != "completed" {
					t.Errorf("status = %q, want completed", completed["status"])
				}
				usage := objAt(t, completed, "usage")
				if numAt(t, usage, "total_tokens") != numAt(t, usage, "input_tokens")+numAt(t, usage, "output_tokens") {
					t.Errorf("usage = %#v", usage)
				}
				output := arrAt(t, completed, "output")
				if len(output) != 1 {
					t.Fatalf("output items = %d, want 1", len(output))
				}
				item := output[0].(map[string]any)
				if strAt(t, item, "type") != "message" {
					t.Errorf("output item type = %q", item["type"])
				}
				part := arrAt(t, item, "content")[0].(map[string]any)
				if strAt(t, part, "type") != "output_text" || strAt(t, part, "text") != "Hello world" {
					t.Errorf("output text part = %#v", part)
				}

			case "/api/chat":
				if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
					t.Errorf("Content-Type = %q, want application/x-ndjson", ct)
				}
				lines, err := parseNDJSON(raw)
				if err != nil {
					t.Fatalf("NDJSON invalid: %v\n%s", err, raw)
				}
				if len(lines) != 4 {
					t.Fatalf("lines = %d, want opening + 2 content + done (%s)", len(lines), raw)
				}
				first := lines[0]
				if strAt(t, first, "model") != model {
					t.Errorf("model = %q, want %q", first["model"], model)
				}
				msg := objAt(t, first, "message")
				if strAt(t, msg, "role") != "assistant" || strAt(t, msg, "content") != "" {
					t.Errorf("opening message = %#v", msg)
				}
				if done, _ := first["done"].(bool); done {
					t.Errorf("opening line done = true")
				}
				var text strings.Builder
				for _, line := range lines[1 : len(lines)-1] {
					text.WriteString(strAt(t, objAt(t, line, "message"), "content"))
					if done, _ := line["done"].(bool); done {
						t.Errorf("content line has done:true")
					}
				}
				if text.String() != "Hello world" {
					t.Errorf("text = %q, want Hello world", text.String())
				}
				last := lines[len(lines)-1]
				if done, _ := last["done"].(bool); !done {
					t.Fatalf("last line done = %v, want true", last["done"])
				}
				if strAt(t, last, "done_reason") != "stop" {
					t.Errorf("done_reason = %q, want stop", last["done_reason"])
				}
				if numAt(t, last, "prompt_eval_count") <= 0 || numAt(t, last, "eval_count") <= 0 {
					t.Errorf("usage counts missing: %#v", last)
				}
			}
		})
	}
}

func TestChatUsageChunkOnlyWhenRequested(t *testing.T) {
	sim := newTestSim(t, nil)
	_, raw := sim.post("/v1/chat/completions", "gpt-5/short", nil, nil)
	if err := validateChatStream(raw); err != nil {
		t.Fatalf("wire invalid: %v", err)
	}
	events := dataEvents(decodeSSE(t, raw))
	for i, ev := range events {
		if ev.Data == "[DONE]" {
			continue
		}
		if _, ok := ev.Obj["usage"]; ok {
			t.Errorf("chunk %d carries usage without stream_options.include_usage: %s", i, ev.Data)
		}
	}
	if len(events) == 0 || events[len(events)-1].Data != "[DONE]" {
		t.Fatalf("stream missing [DONE]")
	}
}

func TestToolCallPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	const wantArgs = `{"location":"San Francisco"}`
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioToolCall)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v\n%s", err, raw)
			}
			switch sf.path {
			case "/v1/messages":
				events := dataEvents(decodeSSE(t, raw))
				var name, id string
				var args strings.Builder
				var stopReason string
				for _, ev := range events {
					switch ev.Name {
					case "content_block_start":
						block := objAt(t, ev.Obj, "content_block")
						if strAt(t, block, "type") == "tool_use" {
							name = strAt(t, block, "name")
							id = strAt(t, block, "id")
						}
					case "content_block_delta":
						d := objAt(t, ev.Obj, "delta")
						if strAt(t, d, "type") == "input_json_delta" {
							args.WriteString(strAt(t, d, "partial_json"))
						}
					case "message_delta":
						stopReason = strAt(t, objAt(t, ev.Obj, "delta"), "stop_reason")
					}
				}
				if name != "get_weather" || id == "" {
					t.Errorf("tool_use block name/id = %q/%q", name, id)
				}
				if args.String() != wantArgs {
					t.Errorf("assembled arguments = %q, want %q", args.String(), wantArgs)
				}
				if stopReason != "tool_use" {
					t.Errorf("stop_reason = %q, want tool_use", stopReason)
				}
				if len(eventsOfKind(sim.records()[len(sim.records())-1], "tool")) < 2 {
					t.Errorf("incremental input not split into multiple deltas")
				}

			case "/v1/chat/completions":
				events := dataEvents(decodeSSE(t, raw))
				var name, id, finishReason string
				var args strings.Builder
				for _, ev := range events {
					if ev.Data == "[DONE]" {
						continue
					}
					choices, _ := ev.Obj["choices"].([]any)
					for _, c := range choices {
						ch := c.(map[string]any)
						if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
							finishReason = fr
						}
						d, _ := ch["delta"].(map[string]any)
						calls, _ := d["tool_calls"].([]any)
						for _, call := range calls {
							tc := call.(map[string]any)
							fn := objAt(t, tc, "function")
							if s, ok := tc["id"].(string); ok && s != "" {
								id = s
							}
							if s, ok := fn["name"].(string); ok && s != "" {
								name = s
							}
							if s, ok := fn["arguments"].(string); ok {
								args.WriteString(s)
							}
						}
					}
				}
				if name != "get_weather" || id == "" {
					t.Errorf("tool call name/id = %q/%q", name, id)
				}
				if args.String() != wantArgs {
					t.Errorf("assembled arguments = %q, want %q", args.String(), wantArgs)
				}
				if finishReason != "tool_calls" {
					t.Errorf("finish_reason = %q, want tool_calls", finishReason)
				}

			case "/v1/responses":
				events := dataEvents(decodeSSE(t, raw))
				var name, callID string
				var args, doneArgs strings.Builder
				var outputItem map[string]any
				for _, ev := range events {
					switch ev.Name {
					case "response.output_item.added":
						item := objAt(t, ev.Obj, "item")
						if strAt(t, item, "type") == "function_call" {
							name = strAt(t, item, "name")
							callID = strAt(t, item, "call_id")
						}
					case "response.function_call_arguments.delta":
						args.WriteString(strAt(t, ev.Obj, "delta"))
					case "response.function_call_arguments.done":
						doneArgs.WriteString(strAt(t, ev.Obj, "arguments"))
					case "response.output_item.done":
						if item := objAt(t, ev.Obj, "item"); strAt(t, item, "type") == "function_call" {
							outputItem = item
						}
					case "response.completed":
						out := arrAt(t, objAt(t, ev.Obj, "response"), "output")
						if len(out) != 1 {
							t.Fatalf("completed output = %#v, want one function_call", out)
						}
					}
				}
				if name != "get_weather" || callID == "" {
					t.Errorf("function_call name/call_id = %q/%q", name, callID)
				}
				if args.String() != wantArgs || doneArgs.String() != wantArgs {
					t.Errorf("arguments delta/done = %q/%q, want %q", args.String(), doneArgs.String(), wantArgs)
				}
				if outputItem == nil || strAt(t, outputItem, "arguments") != wantArgs {
					t.Errorf("function_call item done = %#v", outputItem)
				}

			case "/api/chat":
				lines, err := parseNDJSON(raw)
				if err != nil {
					t.Fatalf("NDJSON invalid: %v", err)
				}
				var name, location, doneReason string
				for _, line := range lines {
					msg, _ := line["message"].(map[string]any)
					calls, _ := msg["tool_calls"].([]any)
					for _, c := range calls {
						tc := c.(map[string]any)
						fn := objAt(t, tc, "function")
						name = strAt(t, fn, "name")
						argsObj, ok := fn["arguments"].(map[string]any)
						if !ok {
							t.Fatalf("ollama tool arguments = %#v, want JSON object", fn["arguments"])
						}
						location = strAt(t, argsObj, "location")
					}
					if dr, ok := line["done_reason"].(string); ok && dr != "" {
						doneReason = dr
					}
				}
				if name != "get_weather" || location != "San Francisco" {
					t.Errorf("tool call = %q(%q)", name, location)
				}
				if doneReason != "tool_calls" {
					t.Errorf("done_reason = %q, want tool_calls", doneReason)
				}
			}
		})
	}
}

func TestMaxTokensPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioMaxTokens)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v\n%s", err, raw)
			}
			switch sf.path {
			case "/v1/messages":
				events := dataEvents(decodeSSE(t, raw))
				var stopReason string
				for _, ev := range events {
					if ev.Name == "message_delta" {
						stopReason = strAt(t, objAt(t, ev.Obj, "delta"), "stop_reason")
					}
				}
				if stopReason != "max_tokens" {
					t.Errorf("stop_reason = %q, want max_tokens", stopReason)
				}
			case "/v1/chat/completions":
				events := dataEvents(decodeSSE(t, raw))
				var finishReason string
				for _, ev := range events {
					if ev.Data == "[DONE]" {
						continue
					}
					choices, _ := ev.Obj["choices"].([]any)
					for _, c := range choices {
						if fr, ok := c.(map[string]any)["finish_reason"].(string); ok && fr != "" {
							finishReason = fr
						}
					}
				}
				if finishReason != "length" {
					t.Errorf("finish_reason = %q, want length", finishReason)
				}
			case "/v1/responses":
				events := dataEvents(decodeSSE(t, raw))
				last := events[len(events)-1]
				if last.Name != "response.incomplete" {
					t.Fatalf("last event = %q, want response.incomplete", last.Name)
				}
				resp := objAt(t, last.Obj, "response")
				if strAt(t, resp, "status") != "incomplete" {
					t.Errorf("status = %q, want incomplete", resp["status"])
				}
				details := objAt(t, resp, "incomplete_details")
				if strAt(t, details, "reason") != "max_output_tokens" {
					t.Errorf("incomplete_details.reason = %q, want max_output_tokens", details["reason"])
				}
			case "/api/chat":
				lines, err := parseNDJSON(raw)
				if err != nil {
					t.Fatalf("NDJSON invalid: %v", err)
				}
				last := lines[len(lines)-1]
				if strAt(t, last, "done_reason") != "length" {
					t.Errorf("done_reason = %q, want length", last["done_reason"])
				}
			}
		})
	}
}

func TestHTTP429And529BeforeStreamBytesPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, scenario := range []string{ScenarioRateLimit, ScenarioOverloaded} {
		wantStatus := http.StatusTooManyRequests
		if scenario == ScenarioOverloaded {
			wantStatus = 529
		}
		for _, sf := range streamSurfaces {
			t.Run(scenario+"/"+sf.name, func(t *testing.T) {
				model := modelFor(sf.path, scenario)
				resp, raw := sim.post(sf.path, model, nil, nil)
				if resp.StatusCode != wantStatus {
					t.Fatalf("status = %d, want %d (%s)", resp.StatusCode, wantStatus, raw)
				}
				if got := resp.Header.Get("Retry-After"); got != "3" {
					t.Errorf("Retry-After = %q, want 3", got)
				}
				if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", ct)
				}
				text := string(raw)
				if strings.HasPrefix(text, "data:") || strings.HasPrefix(text, "event:") || strings.HasPrefix(text, ":") {
					t.Fatalf("error response leaked stream bytes: %q", text)
				}
				var body map[string]any
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Fatalf("error body not JSON: %v (%s)", err, raw)
				}
				switch sf.path {
				case "/v1/messages":
					if strAt(t, body, "type") != "error" {
						t.Errorf("body.type = %q, want error", body["type"])
					}
					e := objAt(t, body, "error")
					wantType := "rate_limit_error"
					if scenario == ScenarioOverloaded {
						wantType = "overloaded_error"
					}
					if strAt(t, e, "type") != wantType || strAt(t, e, "message") == "" {
						t.Errorf("anthropic error = %#v", e)
					}
				case "/v1/chat/completions", "/v1/responses":
					e := objAt(t, body, "error")
					wantType := "rate_limit_exceeded"
					if scenario == ScenarioOverloaded {
						wantType = "server_error"
					}
					if strAt(t, e, "type") != wantType || strAt(t, e, "message") == "" {
						t.Errorf("openai error = %#v", e)
					}
				case "/api/chat":
					if strAt(t, body, "error") == "" {
						t.Errorf("ollama error body = %#v", body)
					}
				}
				recs := sim.records()
				rec := recs[len(recs)-1]
				if rec.Scenario != scenario || rec.FinalStatus != wantStatus {
					t.Errorf("record scenario/status = %q/%d, want %q/%d", rec.Scenario, rec.FinalStatus, scenario, wantStatus)
				}
				if len(rec.Events) != 1 || rec.Events[0].Kind != "http_error" || rec.Events[0].Wire != text {
					t.Errorf("recorded events = %#v, want one http_error with body %q", rec.Events, text)
				}
			})
		}
	}
}

func TestMidstreamErrorPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioMidstreamError)
			if sf.path == "/v1/chat/completions" {
				// Chat Completions documents no in-band mid-stream error
				// frame; the failure is an interrupted stream without
				// [DONE] or the final usage chunk.
				resp, raw, readErr := sim.postPartial(sf.path, model)
				if resp == nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("response = %#v, want 200 before interruption", resp)
				}
				if readErr == nil {
					t.Fatalf("chat midstream_error completed cleanly; want abrupt interruption (body=%q)", raw)
				}
				if err := validateChatStream(raw); err == nil {
					t.Fatalf("interrupted chat stream passed validator (body=%q)", raw)
				}
				if strings.Contains(string(raw), "[DONE]") {
					t.Errorf("interrupted chat stream carried [DONE]")
				}
				rec := sim.waitRecord(func(r Record) bool {
					return r.Model == model && countKind(r, "truncated") == 1
				}, 2*time.Second)
				if countKind(rec, "error") != 0 {
					t.Errorf("chat midstream_error invented an error frame: %v", kinds(rec))
				}
				return
			}
			resp, raw := sim.post(sf.path, model, nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			switch sf.path {
			case "/v1/messages":
				events := dataEvents(decodeSSE(t, raw))
				last := events[len(events)-1]
				if last.Name != "error" {
					t.Fatalf("last event = %q, want error", last.Name)
				}
				inner := objAt(t, last.Obj, "error")
				if strAt(t, inner, "type") != "overloaded_error" || strAt(t, inner, "message") == "" {
					t.Errorf("error payload = %#v", inner)
				}
			case "/v1/responses":
				events := dataEvents(decodeSSE(t, raw))
				last := events[len(events)-1]
				if last.Name != "error" {
					t.Fatalf("last event = %q, want error", last.Name)
				}
				if strAt(t, last.Obj, "code") != "server_error" || strAt(t, last.Obj, "message") == "" {
					t.Errorf("responses error event = %#v", last.Obj)
				}
				if _, ok := last.Obj["param"]; !ok {
					t.Errorf("responses error event missing param member: %#v", last.Obj)
				}
			case "/api/chat":
				lines, err := parseNDJSON(raw)
				if err != nil {
					t.Fatalf("NDJSON invalid: %v", err)
				}
				last := lines[len(lines)-1]
				if strAt(t, last, "error") == "" {
					t.Errorf("last line = %#v, want error object", last)
				}
				if _, ok := last["done"]; ok {
					t.Errorf("error line should follow the documented error object shape, got %#v", last)
				}
			}
			recs := sim.records()
			if got := kinds(recs[len(recs)-1]); got[len(got)-1] != "error" {
				t.Errorf("recorded kinds = %v, want terminal error", got)
			}
		})
	}
}

func TestTruncatedPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioTruncated)
			resp, raw, readErr := sim.postPartial(sf.path, model)
			if resp == nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("response = %#v, want 200 before truncation", resp)
			}
			if readErr == nil {
				t.Fatalf("client read completed cleanly; truncation is not observable (body=%q)", raw)
			}
			if err := validateForPath(sf.path, raw); err == nil {
				t.Fatalf("truncated stream passed the validator (body=%q)", raw)
			}
			rec := sim.waitRecord(func(r Record) bool {
				return r.Model == model && countKind(r, "truncated") == 1
			}, 2*time.Second)
			if rec.DisconnectedAt != nil {
				t.Errorf("server-side truncation recorded as client disconnect: %v", rec.DisconnectedAt)
			}
			if rec.FinalStatus != http.StatusOK {
				t.Errorf("final status = %d, want 200", rec.FinalStatus)
			}
			// The truncation must happen after bytes reached the client.
			if len(raw) == 0 {
				t.Error("no bytes reached the client before truncation")
			}
		})
	}
}

func TestMalformedPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioMalformed)
			resp, raw := sim.post(sf.path, model, nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if err := validateForPath(sf.path, raw); err == nil {
				t.Fatalf("malformed stream passed the validator (body=%q)", raw)
			}
			rec := sim.waitRecord(func(r Record) bool {
				return r.Model == model && countKind(r, "malformed") == 1
			}, 2*time.Second)
			evs := eventsOfKind(rec, "malformed")
			if len(evs) != 1 || evs[0].Wire == "" {
				t.Fatalf("malformed event = %#v, want recorded wire bytes", evs)
			}
		})
	}
}

func TestFragmentedPerSurface(t *testing.T) {
	sim := newTestSim(t, nil)
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioFragmented)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("fragmented stream invalid: %v\n%s", err, raw)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			fragmented := 0
			for _, ev := range rec.Events {
				if ev.Fragments > 1 {
					fragmented++
				}
			}
			if fragmented == 0 {
				t.Fatalf("no event recorded as fragmented: %#v", rec.Events)
			}
			if joinedWire(rec) != string(raw) {
				t.Errorf("recorded wire bytes differ from received body")
			}
		})
	}
}

func TestLongOutputAtLeast1000TokensPerSurface(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 0
		c.LongTokens = 1000
	})
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioLongOutput)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("long stream invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			if got := countKind(rec, "text"); got < 1000 {
				t.Errorf("text delta events = %d, want >= 1000", got)
			}
			// Independently count delta frames on the wire.
			switch sf.path {
			case "/v1/messages":
				n := 0
				for _, ev := range dataEvents(decodeSSE(t, raw)) {
					if ev.Name == "content_block_delta" {
						if strAt(t, objAt(t, ev.Obj, "delta"), "type") == "text_delta" {
							n++
						}
					}
				}
				if n < 1000 {
					t.Errorf("wire text_delta events = %d, want >= 1000", n)
				}
			case "/v1/chat/completions":
				n := 0
				for _, ev := range dataEvents(decodeSSE(t, raw)) {
					if ev.Data == "[DONE]" {
						continue
					}
					for _, c := range arrAt(t, ev.Obj, "choices") {
						d := objAt(t, c.(map[string]any), "delta")
						if s, _ := d["content"].(string); s != "" {
							n++
						}
					}
				}
				if n < 1000 {
					t.Errorf("wire content chunks = %d, want >= 1000", n)
				}
			case "/v1/responses":
				n := 0
				for _, ev := range dataEvents(decodeSSE(t, raw)) {
					if ev.Name == "response.output_text.delta" {
						n++
					}
				}
				if n < 1000 {
					t.Errorf("wire output_text.delta events = %d, want >= 1000", n)
				}
			case "/api/chat":
				lines, err := parseNDJSON(raw)
				if err != nil {
					t.Fatalf("NDJSON invalid: %v", err)
				}
				n := 0
				for _, line := range lines[:len(lines)-1] {
					msg := objAt(t, line, "message")
					if s, _ := msg["content"].(string); s != "" {
						n++
					}
				}
				if n < 1000 {
					t.Errorf("wire content lines = %d, want >= 1000", n)
				}
			}
		})
	}
}
