package streamsim

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testSim struct {
	t    *testing.T
	srv  *Server
	ts   *httptest.Server
	base string
}

func newTestSim(t *testing.T, mutate func(*Config)) *testSim {
	t.Helper()
	cfg := Config{
		TTFT:                80 * time.Millisecond,
		InterToken:          10 * time.Millisecond,
		KeepaliveInterval:   20 * time.Millisecond,
		FragmentDelay:       time.Millisecond,
		RetryAfter:          3 * time.Second,
		LongTokens:          1000,
		MaxRequests:         64,
		MaxEventsPerRequest: 4096,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv := New(cfg)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &testSim{t: t, srv: srv, ts: ts, base: ts.URL}
}

func (s *testSim) request(path, model string, extra map[string]any, headers map[string]string) *http.Request {
	s.t.Helper()
	payload := map[string]any{"model": model, "stream": true}
	for k, v := range extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		s.t.Fatalf("marshal request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, s.base+path, bytes.NewReader(raw))
	if err != nil {
		s.t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func (s *testSim) post(path, model string, extra map[string]any, headers map[string]string) (*http.Response, []byte) {
	s.t.Helper()
	req := s.request(path, model, extra, headers)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatalf("read %s response: %v", path, err)
	}
	return resp, body
}

// postPartial is post without failing on a read error (truncated streams).
func (s *testSim) postPartial(path, model string) (*http.Response, []byte, error) {
	s.t.Helper()
	req := s.request(path, model, nil, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	return resp, body, readErr
}

func (s *testSim) records() []Record {
	s.t.Helper()
	resp, err := http.Get(s.base + "/__sim/requests")
	if err != nil {
		s.t.Fatalf("GET requests: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("GET requests status = %d", resp.StatusCode)
	}
	var out []Record
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		s.t.Fatalf("decode records: %v", err)
	}
	return out
}

func (s *testSim) reset() {
	s.t.Helper()
	resp, err := http.Post(s.base+"/__sim/reset", "application/json", nil)
	if err != nil {
		s.t.Fatalf("POST reset: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		s.t.Fatalf("reset status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
}

func (s *testSim) waitRecord(match func(Record) bool, timeout time.Duration) Record {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, rec := range s.records() {
			if match(rec) {
				return rec
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatalf("no matching record within %s", timeout)
	return Record{}
}

type parsedSSE struct {
	Name    string
	Data    string
	Obj     map[string]any
	Comment bool
}

// parseSSE implements the WHATWG event-stream field rules used on the wire:
// comments start with ':', fields split at the first colon with one leading
// space stripped, and only blank lines dispatch.
func parseSSE(raw []byte) ([]parsedSSE, error) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var out []parsedSSE
	var name string
	var data []string
	flush := func() {
		if len(data) > 0 {
			out = append(out, parsedSSE{Name: name, Data: strings.Join(data, "\n")})
		}
		name = ""
		data = nil
	}
	for _, line := range lines {
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			out = append(out, parsedSSE{Comment: true, Data: strings.TrimPrefix(line, ":")})
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found {
			value = strings.TrimPrefix(value, " ")
		}
		switch field {
		case "event":
			name = value
		case "data":
			data = append(data, value)
		}
	}
	// A pending undispatched event at EOF is discarded (WHATWG SSE).
	return out, nil
}

func decodeSSE(t *testing.T, raw []byte) []parsedSSE {
	t.Helper()
	events, err := parseSSE(raw)
	if err != nil {
		t.Fatalf("parse SSE: %v", err)
	}
	for i := range events {
		if events[i].Comment || events[i].Data == "" || events[i].Data == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(events[i].Data), &obj); err != nil {
			t.Fatalf("event %d (%q) data is not JSON: %v (%s)", i, events[i].Name, err, events[i].Data)
		}
		events[i].Obj = obj
	}
	return events
}

func dataEvents(events []parsedSSE) []parsedSSE {
	out := make([]parsedSSE, 0, len(events))
	for _, ev := range events {
		if !ev.Comment {
			out = append(out, ev)
		}
	}
	return out
}

func eventNames(events []parsedSSE) []string {
	var names []string
	for _, ev := range events {
		if ev.Comment {
			continue
		}
		names = append(names, ev.Name)
	}
	return names
}

// validateAnthropicStream checks the documented Messages stream shape:
// named SSE events whose data.type matches the event name, first event
// message_start, terminating message_delta + message_stop (or a terminal
// error event).
func validateAnthropicStream(raw []byte) error {
	events, err := parseSSE(raw)
	if err != nil {
		return err
	}
	var names []string
	for _, ev := range events {
		if ev.Comment {
			continue
		}
		if ev.Name == "" || ev.Data == "" {
			return fmt.Errorf("anthropic: event with empty name or data")
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &obj); err != nil {
			return fmt.Errorf("anthropic: event %q: %w", ev.Name, err)
		}
		if got, _ := obj["type"].(string); got != ev.Name {
			return fmt.Errorf("anthropic: event name %q but data.type %q", ev.Name, got)
		}
		names = append(names, ev.Name)
	}
	if len(names) == 0 {
		return errors.New("anthropic: no events")
	}
	if names[0] != "message_start" {
		return fmt.Errorf("anthropic: first event %q, want message_start", names[0])
	}
	if names[len(names)-1] == "error" {
		return nil
	}
	if names[len(names)-1] != "message_stop" {
		return fmt.Errorf("anthropic: last event %q, want message_stop", names[len(names)-1])
	}
	sawDelta := false
	for _, n := range names {
		if n == "message_delta" {
			sawDelta = true
		}
	}
	if !sawDelta {
		return errors.New("anthropic: missing message_delta before message_stop")
	}
	return nil
}

// validateChatStream checks the documented Chat Completions stream shape:
// data-only SSE chunks terminated by data: [DONE], with a finish_reason
// chunk (or a terminal error chunk carrying a top-level error object).
func validateChatStream(raw []byte) error {
	events, err := parseSSE(raw)
	if err != nil {
		return err
	}
	var datas []string
	for _, ev := range events {
		if ev.Comment {
			continue
		}
		if ev.Name != "" {
			return fmt.Errorf("chat: event: line %q is not part of the data-only wire", ev.Name)
		}
		datas = append(datas, ev.Data)
	}
	if len(datas) == 0 {
		return errors.New("chat: no chunks")
	}
	finishSeen := false
	for i, d := range datas {
		if d == "[DONE]" {
			if i != len(datas)-1 {
				return errors.New("chat: [DONE] before end of stream")
			}
			break
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(d), &obj); err != nil {
			return fmt.Errorf("chat: chunk %d: %w", i, err)
		}
		if _, ok := obj["error"]; ok {
			if i != len(datas)-1 {
				return errors.New("chat: error chunk not terminal")
			}
			return nil
		}
		choices, _ := obj["choices"].([]any)
		for _, c := range choices {
			ch, _ := c.(map[string]any)
			if fr, ok := ch["finish_reason"]; ok && fr != nil {
				finishSeen = true
			}
		}
	}
	if datas[len(datas)-1] != "[DONE]" {
		return fmt.Errorf("chat: last data %q, want [DONE]", datas[len(datas)-1])
	}
	if !finishSeen {
		return errors.New("chat: missing finish_reason chunk")
	}
	return nil
}

// validateResponsesStream checks the documented Responses stream shape:
// named SSE events whose data.type matches the event name and carries a
// monotonic sequence_number, starting at response.created and ending at one
// of the terminal events (completed, incomplete, failed, error).
func validateResponsesStream(raw []byte) error {
	events, err := parseSSE(raw)
	if err != nil {
		return err
	}
	var names []string
	lastSeq := -1
	for _, ev := range events {
		if ev.Comment {
			continue
		}
		if ev.Name == "" || ev.Data == "" {
			return fmt.Errorf("responses: event with empty name or data")
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &obj); err != nil {
			return fmt.Errorf("responses: event %q: %w", ev.Name, err)
		}
		typ, _ := obj["type"].(string)
		if typ != ev.Name {
			return fmt.Errorf("responses: event name %q but data.type %q", ev.Name, typ)
		}
		seq, ok := obj["sequence_number"].(float64)
		if !ok {
			return fmt.Errorf("responses: event %q missing sequence_number", ev.Name)
		}
		if int(seq) <= lastSeq {
			return fmt.Errorf("responses: event %q sequence_number %d not increasing", ev.Name, int(seq))
		}
		lastSeq = int(seq)
		names = append(names, ev.Name)
	}
	if len(names) == 0 {
		return errors.New("responses: no events")
	}
	if names[0] != "response.created" {
		return fmt.Errorf("responses: first event %q, want response.created", names[0])
	}
	switch names[len(names)-1] {
	case "response.completed", "response.incomplete", "response.failed", "error":
		return nil
	default:
		return fmt.Errorf("responses: last event %q is not terminal", names[len(names)-1])
	}
}

// parseNDJSON decodes every non-empty line as a JSON object.
func parseNDJSON(raw []byte) ([]map[string]any, error) {
	text := strings.TrimRight(string(raw), "\n")
	if text == "" {
		return nil, errors.New("ollama: empty body")
	}
	lines := strings.Split(text, "\n")
	out := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		if line == "" {
			return nil, fmt.Errorf("ollama: blank line %d (NDJSON forbids empty lines here)", i)
		}
		if strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") {
			return nil, fmt.Errorf("ollama: line %d uses SSE framing", i)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			return nil, fmt.Errorf("ollama: line %d: %w", i, err)
		}
		out = append(out, obj)
	}
	return out, nil
}

// validateOllamaStream checks the documented /api/chat NDJSON shape: valid
// JSON objects per line, a message framing line first, and a final done:true
// line carrying done_reason (or a terminal error line).
func validateOllamaStream(raw []byte) error {
	lines, err := parseNDJSON(raw)
	if err != nil {
		return err
	}
	if len(lines) == 0 {
		return errors.New("ollama: no lines")
	}
	if _, ok := lines[0]["model"]; !ok {
		return errors.New("ollama: first line missing model")
	}
	if _, ok := lines[0]["message"]; !ok {
		return errors.New("ollama: first line missing message")
	}
	last := lines[len(lines)-1]
	if msg, ok := last["error"].(string); ok && msg != "" {
		return nil
	}
	done, _ := last["done"].(bool)
	if !done {
		return errors.New("ollama: last line is not done:true or an error object")
	}
	if _, ok := last["done_reason"]; !ok {
		return errors.New("ollama: done line missing done_reason")
	}
	for i := 0; i < len(lines)-1; i++ {
		if done, _ := lines[i]["done"].(bool); done {
			return fmt.Errorf("ollama: done:true on line %d is not terminal", i)
		}
		if msg, ok := lines[i]["error"].(string); ok && msg != "" {
			return fmt.Errorf("ollama: error on line %d is not terminal", i)
		}
	}
	return nil
}

func validateForPath(path string, raw []byte) error {
	switch path {
	case "/v1/messages":
		return validateAnthropicStream(raw)
	case "/v1/chat/completions":
		return validateChatStream(raw)
	case "/v1/responses":
		return validateResponsesStream(raw)
	case "/api/chat":
		return validateOllamaStream(raw)
	default:
		return fmt.Errorf("unknown path %s", path)
	}
}

// truncateToBeforeTerminal strips the final wire event from a valid stream.
func truncateToBeforeTerminal(path string, raw []byte) []byte {
	text := string(raw)
	switch path {
	case "/api/chat":
		lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
		return []byte(strings.Join(lines[:len(lines)-1], "\n") + "\n")
	default:
		// Drop the last dispatched event (everything from the previous
		// blank line that starts the final frame).
		trimmed := strings.TrimRight(text, "\n")
		idx := strings.LastIndex(trimmed, "\n\n")
		if idx < 0 {
			return nil
		}
		return []byte(trimmed[:idx+2] + "\n")
	}
}

func countKind(rec Record, kind string) int {
	n := 0
	for _, ev := range rec.Events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func kinds(rec Record) []string {
	out := make([]string, len(rec.Events))
	for i, ev := range rec.Events {
		out[i] = ev.Kind
	}
	return out
}

func eventsOfKind(rec Record, kind string) []Event {
	var out []Event
	for _, ev := range rec.Events {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func joinedWire(rec Record) string {
	var b strings.Builder
	for _, ev := range rec.Events {
		b.WriteString(ev.Wire)
	}
	return b.String()
}

func objAt(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("field %q = %#v, want object", key, m[key])
	}
	return v
}

func arrAt(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	if !ok {
		t.Fatalf("field %q = %#v, want array", key, m[key])
	}
	return v
}

func strAt(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key].(string)
	if !ok {
		t.Fatalf("field %q = %#v, want string", key, m[key])
	}
	return v
}

func numAt(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("field %q = %#v, want number", key, m[key])
	}
	return v
}
