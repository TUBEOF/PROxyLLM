package streamsim

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func anthropicText(t *testing.T, raw []byte) string {
	t.Helper()
	var b strings.Builder
	for _, ev := range dataEvents(decodeSSE(t, raw)) {
		if ev.Name != "content_block_delta" {
			continue
		}
		d := objAt(t, ev.Obj, "delta")
		if strAt(t, d, "type") == "text_delta" {
			b.WriteString(strAt(t, d, "text"))
		}
	}
	return b.String()
}

func anthropicStopReason(t *testing.T, raw []byte) string {
	t.Helper()
	var reason string
	for _, ev := range dataEvents(decodeSSE(t, raw)) {
		if ev.Name == "message_delta" {
			reason = strAt(t, objAt(t, ev.Obj, "delta"), "stop_reason")
		}
	}
	return reason
}

func TestScenarioSelectionAndFallback(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 0
		c.TTFT = 0
	})
	cases := []struct {
		model      string
		want       string
		wantText   string
		wantStop   string
		wantStatus string
	}{
		{"short", ScenarioShort, "Hello world", "end_turn", ""},
		{"slow_text", ScenarioSlowText, "Slow text stream tokens", "end_turn", ""},
		{"claude-sonnet-5/slow_text", ScenarioSlowText, "Slow text stream tokens", "end_turn", ""},
		{"gpt-5/tool_call", ScenarioToolCall, "", "tool_use", ""},
		{"claude-sonnet-5/silent_ttft", ScenarioSilentTTFT, "Hello world", "end_turn", ""},
		{"vendor/gpt-5/max_tokens", ScenarioMaxTokens, "Truncated answer", "max_tokens", ""},
		{"claude-sonnet-5/unknown_scenario", ScenarioShort, "Hello world", "end_turn", ""},
		{"gpt-5", ScenarioShort, "Hello world", "end_turn", ""},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			sim.reset()
			resp, raw := sim.post("/v1/messages", tc.model, nil, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if err := validateAnthropicStream(raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			if len(recs) != 1 {
				t.Fatalf("records = %d, want 1", len(recs))
			}
			rec := recs[0]
			if rec.Scenario != tc.want {
				t.Errorf("scenario = %q, want %q", rec.Scenario, tc.want)
			}
			if rec.Model != tc.model {
				t.Errorf("model = %q, want %q", rec.Model, tc.model)
			}
			if tc.wantText != "" {
				if got := anthropicText(t, raw); got != tc.wantText {
					t.Errorf("text = %q, want %q", got, tc.wantText)
				}
			}
			if tc.wantStop != "" {
				if got := anthropicStopReason(t, raw); got != tc.wantStop {
					t.Errorf("stop_reason = %q, want %q", got, tc.wantStop)
				}
			}
		})
	}
}

func TestRecordingContentsHeadersAndReset(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 0
	})

	headers := map[string]string{
		"anthropic-beta": "test-beta",
		"user-agent":     "streamsim-test",
		"Authorization":  "Bearer sim-secret-token",
		"x-api-key":      "sk-sim-secret-key",
		"X-Ignored-Head": "not-recorded",
	}
	_, rawAnthropic := sim.post("/v1/messages", "claude-sonnet-5/short", nil, headers)
	_, rawOllama := sim.post("/api/chat", "llama3.3/short", nil, nil)

	recs := sim.records()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	rec := recs[0]
	if rec.Path != "/v1/messages" || rec.Model != "claude-sonnet-5/short" || rec.Scenario != ScenarioShort {
		t.Errorf("record identity = %+v", rec)
	}
	if rec.FinalStatus != http.StatusOK || rec.DisconnectedAt != nil {
		t.Errorf("status/disconnect = %d/%v", rec.FinalStatus, rec.DisconnectedAt)
	}
	if rec.StartedAt.IsZero() {
		t.Error("StartedAt is zero")
	}
	if rec.Headers["content-type"] == "" || rec.Headers["anthropic-beta"] != "test-beta" || rec.Headers["user-agent"] != "streamsim-test" {
		t.Errorf("headers of interest = %#v", rec.Headers)
	}
	for _, forbidden := range []string{"authorization", "x-api-key", "x-ignored-head"} {
		if _, ok := rec.Headers[forbidden]; ok {
			t.Errorf("recorded forbidden header %q: %#v", forbidden, rec.Headers)
		}
	}
	if len(rec.Events) == 0 {
		t.Fatal("no events recorded")
	}
	if joinedWire(rec) != string(rawAnthropic) {
		t.Errorf("recorded wire bytes differ from response body:\nrecorded=%q\nbody=%q", joinedWire(rec), rawAnthropic)
	}
	var lastAt time.Duration
	for i, ev := range rec.Events {
		if ev.Wire == "" {
			t.Errorf("event %d has empty wire bytes", i)
		}
		if ev.At < 0 || ev.At < lastAt {
			t.Errorf("event %d At = %s, previous %s (not monotonic)", i, ev.At, lastAt)
		}
		lastAt = ev.At
	}
	if rec2 := recs[1]; rec2.Path != "/api/chat" || joinedWire(rec2) != string(rawOllama) || rec2.FinalStatus != http.StatusOK {
		t.Errorf("second record = %+v", rec2)
	}

	// Reset clears recordings and the list endpoint serialises an empty array.
	sim.reset()
	resp, err := http.Get(sim.base + "/__sim/requests")
	if err != nil {
		t.Fatalf("GET requests after reset: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read requests after reset: %v", err)
	}
	if strings.TrimSpace(string(body)) != "[]" {
		t.Errorf("requests after reset = %q, want []", strings.TrimSpace(string(body)))
	}
	sim.post("/api/chat", "llama3.3/short", nil, nil)
	if got := len(sim.records()); got != 1 {
		t.Errorf("records after new request = %d, want 1", got)
	}
}

func TestHealthz(t *testing.T) {
	sim := newTestSim(t, nil)
	resp, err := http.Get(sim.base + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if string(body) != "ok\n" {
		t.Errorf("body = %q, want ok", string(body))
	}
	if len(sim.records()) != 0 {
		t.Errorf("healthz recorded as a simulated request")
	}
}

func TestRecordingBounds(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 0
		c.MaxRequests = 2
		c.MaxEventsPerRequest = 3
	})
	for _, model := range []string{"a/short", "b/short", "c/short"} {
		_, raw := sim.post("/v1/messages", model, nil, nil)
		if err := validateAnthropicStream(raw); err != nil {
			t.Fatalf("%s stream invalid despite recording bound: %v", model, err)
		}
	}
	recs := sim.records()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want bounded to 2", len(recs))
	}
	if recs[0].Model != "b/short" || recs[1].Model != "c/short" {
		t.Errorf("retained models = %q, %q; want newest two", recs[0].Model, recs[1].Model)
	}
	for _, rec := range recs {
		if len(rec.Events) != 3 {
			t.Errorf("record %q events = %d, want capped at 3", rec.Model, len(rec.Events))
		}
	}
}

func TestConcurrentRequests(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 1500 * time.Microsecond
		c.TTFT = 0
		c.MaxRequests = 64
	})
	type job struct {
		path     string
		scenario string
	}
	jobs := []job{}
	for _, sf := range streamSurfaces {
		jobs = append(jobs, job{sf.path, ScenarioShort}, job{sf.path, ScenarioSlowText})
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(jobs)*2)
	for round := 0; round < 2; round++ {
		for _, j := range jobs {
			wg.Add(1)
			go func(j job) {
				defer wg.Done()
				model := modelFor(j.path, j.scenario)
				payload, _ := json.Marshal(map[string]any{"model": model, "stream": true})
				req, err := http.NewRequest(http.MethodPost, sim.base+j.path, strings.NewReader(string(payload)))
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					errs <- fmt.Errorf("POST %s: %w", j.path, err)
					return
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					errs <- fmt.Errorf("read %s: %w", j.path, err)
					return
				}
				if resp.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("%s status %d", j.path, resp.StatusCode)
					return
				}
				if err := validateForPath(j.path, body); err != nil {
					errs <- fmt.Errorf("%s wire invalid: %w", j.path, err)
				}
			}(j)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	recs := sim.records()
	if len(recs) != len(jobs)*2 {
		t.Fatalf("records = %d, want %d", len(recs), len(jobs)*2)
	}
	for _, rec := range recs {
		if rec.FinalStatus != http.StatusOK || len(rec.Events) == 0 {
			t.Errorf("record %+v incomplete", rec)
		}
	}
}

func TestFirstByteFlushAndLongTTFT(t *testing.T) {
	const ttft = 200 * time.Millisecond
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = ttft
		c.InterToken = 0
	})
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioLongTTFT)
			start := time.Now()
			req := sim.request(sf.path, model, nil, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			br := bufio.NewReader(resp.Body)
			type firstLine struct {
				line string
				at   time.Duration
				err  error
			}
			ch := make(chan firstLine, 1)
			go func() {
				line, err := br.ReadString('\n')
				ch <- firstLine{line: line, at: time.Since(start), err: err}
			}()
			var first firstLine
			select {
			case first = <-ch:
			case <-time.After(ttft / 2):
				t.Fatalf("no first line within %s; first byte was buffered until the end", ttft/2)
			}
			if first.err != nil {
				t.Fatalf("read first line: %v", first.err)
			}
			if first.at >= ttft/2 {
				t.Errorf("first line arrived after %s, want immediately flushed (TTFT %s)", first.at, ttft)
			}
			rest, err := io.ReadAll(br)
			if err != nil {
				t.Fatalf("read rest: %v", err)
			}
			raw := append([]byte(first.line), rest...)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			if rec.Model != model || rec.Scenario != ScenarioLongTTFT {
				t.Fatalf("record identity = %+v", rec)
			}
			if countKind(rec, "keepalive") != 0 {
				t.Errorf("long_ttft emitted keepalives without keepalive requested")
			}
			opens := eventsOfKind(rec, "open")
			if len(opens) == 0 || opens[0].At >= ttft-40*time.Millisecond {
				t.Errorf("opening event At = %v, want immediate", opens)
			}
			text := eventsOfKind(rec, "text")
			if len(text) == 0 {
				t.Fatal("no text events recorded")
			}
			if text[0].At < ttft-30*time.Millisecond {
				t.Errorf("first text delta at %s, want delayed by TTFT %s", text[0].At, ttft)
			}
			if text[0].At > ttft+300*time.Millisecond {
				t.Errorf("first text delta at %s, far beyond TTFT %s", text[0].At, ttft)
			}
		})
	}
}

func TestLongTTFTOpensOncePerSurface(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = 10 * time.Millisecond
		c.InterToken = 0
		c.KeepaliveInterval = 2 * time.Millisecond
	})
	for _, scenario := range []string{ScenarioLongTTFT, ScenarioLongTTFTKeepalive, ScenarioSilentTTFT} {
		for _, sf := range streamSurfaces {
			t.Run(scenario+"/"+sf.name, func(t *testing.T) {
				sim.reset()
				model := modelFor(sf.path, scenario)
				_, raw := sim.post(sf.path, model, nil, nil)
				if err := validateForPath(sf.path, raw); err != nil {
					t.Fatalf("wire invalid: %v", err)
				}
				recs := sim.records()
				if len(recs) != 1 {
					t.Fatalf("records = %d, want 1", len(recs))
				}
				rec := recs[0]

				wantOpenKinds := 1
				switch sf.path {
				case "/v1/messages":
					starts := 0
					for _, ev := range dataEvents(decodeSSE(t, raw)) {
						if ev.Name == "message_start" {
							starts++
						}
					}
					if starts != 1 {
						t.Errorf("message_start events = %d, want exactly 1", starts)
					}
				case "/v1/chat/completions":
					roles := 0
					for _, ev := range dataEvents(decodeSSE(t, raw)) {
						if ev.Data == "[DONE]" {
							continue
						}
						for _, c := range arrAt(t, ev.Obj, "choices") {
							d := objAt(t, c.(map[string]any), "delta")
							if role, _ := d["role"].(string); role == "assistant" {
								roles++
							}
						}
					}
					if roles != 1 {
						t.Errorf("assistant role chunks = %d, want exactly 1", roles)
					}
				case "/v1/responses":
					wantOpenKinds = 2 // response.created + response.in_progress
					created, inProgress := 0, 0
					for _, ev := range dataEvents(decodeSSE(t, raw)) {
						switch ev.Name {
						case "response.created":
							created++
						case "response.in_progress":
							inProgress++
						}
					}
					if created != 1 || inProgress != 1 {
						t.Errorf("response.created/in_progress = %d/%d, want 1/1", created, inProgress)
					}
				case "/api/chat":
					lines, err := parseNDJSON(raw)
					if err != nil {
						t.Fatalf("NDJSON invalid: %v", err)
					}
					if len(lines) == 0 {
						t.Fatal("no NDJSON lines")
					}
					msg := objAt(t, lines[0], "message")
					if strAt(t, msg, "role") != "assistant" || strAt(t, msg, "content") != "" {
						t.Errorf("first line message = %#v, want opening assistant frame", msg)
					}
				}
				if got := countKind(rec, "open"); got != wantOpenKinds {
					t.Errorf("recorded open events = %d, want %d (kinds=%v)", got, wantOpenKinds, kinds(rec))
				}
			})
		}
	}
}

func TestSilentTTFTWithholdsHeadersUntilTTFT(t *testing.T) {
	const ttft = 200 * time.Millisecond
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = ttft
		c.InterToken = 0
	})
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioSilentTTFT)
			start := time.Now()
			req := sim.request(sf.path, model, nil, nil)
			resp, err := http.DefaultClient.Do(req)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if elapsed < ttft/2 {
				t.Errorf("HTTP headers arrived after %s, want withheld until TTFT %s", elapsed, ttft)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			if err := validateForPath(sf.path, body); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			if rec.Model != model || rec.Scenario != ScenarioSilentTTFT || rec.FinalStatus != http.StatusOK {
				t.Fatalf("record identity = %+v", rec)
			}
			if countKind(rec, "keepalive") != 0 {
				t.Errorf("silent_ttft emitted keepalives; zero bytes must precede TTFT")
			}
			opens := eventsOfKind(rec, "open")
			if len(opens) == 0 || opens[0].At < ttft-50*time.Millisecond {
				t.Errorf("opening event At = %v, want withheld until TTFT %s", opens, ttft)
			}
			text := eventsOfKind(rec, "text")
			if len(text) == 0 || text[0].At < ttft-50*time.Millisecond {
				t.Errorf("first text event %v, want after TTFT %s", text, ttft)
			}
		})
	}
}

func TestInterTokenGapAndSlowThinking(t *testing.T) {
	const gap = 12 * time.Millisecond
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = gap
		c.TTFT = 0
	})
	for _, sf := range streamSurfaces {
		t.Run(sf.name+"/slow_text", func(t *testing.T) {
			model := modelFor(sf.path, ScenarioSlowText)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			text := eventsOfKind(rec, "text")
			if len(text) != len(slowTextTokens) {
				t.Fatalf("text deltas = %d, want %d", len(text), len(slowTextTokens))
			}
			for i := 1; i < len(text); i++ {
				d := text[i].At - text[i-1].At
				if d < gap-2*time.Millisecond {
					t.Errorf("gap %d = %s, want >= %s", i, d, gap-2*time.Millisecond)
				}
				if d > gap+200*time.Millisecond {
					t.Errorf("gap %d = %s, unexpectedly long", i, d)
				}
			}
		})
		t.Run(sf.name+"/slow_thinking", func(t *testing.T) {
			model := modelFor(sf.path, ScenarioSlowThinking)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			thinking := eventsOfKind(rec, "thinking")
			if len(thinking) != len(slowThinkingTokens) {
				t.Fatalf("thinking deltas = %d, want %d", len(thinking), len(slowThinkingTokens))
			}
			for i := 1; i < len(thinking); i++ {
				if d := thinking[i].At - thinking[i-1].At; d < gap-2*time.Millisecond {
					t.Errorf("thinking gap %d = %s, want >= %s", i, d, gap-2*time.Millisecond)
				}
			}
			assertThinkingWire(t, sf.path, raw)
		})
	}
}

func assertThinkingWire(t *testing.T, path string, raw []byte) {
	t.Helper()
	const want = "Let me think carefully"
	switch path {
	case "/v1/messages":
		var b strings.Builder
		sig := ""
		for _, ev := range dataEvents(decodeSSE(t, raw)) {
			if ev.Name != "content_block_delta" {
				continue
			}
			d := objAt(t, ev.Obj, "delta")
			switch strAt(t, d, "type") {
			case "thinking_delta":
				b.WriteString(strAt(t, d, "thinking"))
			case "signature_delta":
				sig = strAt(t, d, "signature")
			case "text_delta":
				t.Errorf("thinking-only stream carried a text delta")
			}
		}
		if b.String() != want {
			t.Errorf("thinking text = %q, want %q", b.String(), want)
		}
		if sig == "" {
			t.Error("missing signature_delta on thinking block")
		}
	case "/v1/chat/completions":
		var b strings.Builder
		for _, ev := range dataEvents(decodeSSE(t, raw)) {
			if ev.Data == "[DONE]" {
				continue
			}
			for _, c := range arrAt(t, ev.Obj, "choices") {
				d := objAt(t, c.(map[string]any), "delta")
				if s, ok := d["reasoning"].(string); ok {
					b.WriteString(s)
				}
				if s, ok := d["content"].(string); ok && s != "" {
					t.Errorf("thinking-only stream carried content delta %q", s)
				}
			}
		}
		if b.String() != want {
			t.Errorf("reasoning deltas = %q, want %q", b.String(), want)
		}
	case "/v1/responses":
		var b strings.Builder
		sawReasoningItem := false
		for _, ev := range dataEvents(decodeSSE(t, raw)) {
			switch ev.Name {
			case "response.output_item.added":
				item := objAt(t, ev.Obj, "item")
				if strAt(t, item, "type") == "reasoning" {
					sawReasoningItem = true
				}
			case "response.reasoning_summary_text.delta":
				b.WriteString(strAt(t, ev.Obj, "delta"))
			case "response.output_text.delta":
				t.Errorf("thinking-only stream carried output_text.delta")
			}
		}
		if !sawReasoningItem {
			t.Error("missing reasoning output item")
		}
		if b.String() != want {
			t.Errorf("reasoning summary = %q, want %q", b.String(), want)
		}
	case "/api/chat":
		lines, err := parseNDJSON(raw)
		if err != nil {
			t.Fatalf("NDJSON invalid: %v", err)
		}
		var b strings.Builder
		for _, line := range lines {
			msg, _ := line["message"].(map[string]any)
			if s, ok := msg["thinking"].(string); ok {
				b.WriteString(s)
			}
			if s, ok := msg["content"].(string); ok && s != "" {
				t.Errorf("thinking-only stream carried content %q", s)
			}
		}
		if b.String() != want {
			t.Errorf("thinking = %q, want %q", b.String(), want)
		}
	}
}

func TestKeepaliveCadencePerSurface(t *testing.T) {
	const (
		ttft     = 100 * time.Millisecond
		interval = 20 * time.Millisecond
	)
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = ttft
		c.KeepaliveInterval = interval
		c.InterToken = 0
	})
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioLongTTFTKeepalive)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("wire invalid: %v", err)
			}
			recs := sim.records()
			rec := recs[len(recs)-1]
			keepalives := eventsOfKind(rec, "keepalive")
			if len(keepalives) < 3 || len(keepalives) > 6 {
				t.Fatalf("keepalives = %d, want ~4 over %s at %s cadence", len(keepalives), ttft, interval)
			}
			for i := 1; i < len(keepalives); i++ {
				if d := keepalives[i].At - keepalives[i-1].At; d < interval-3*time.Millisecond {
					t.Errorf("keepalive gap %d = %s, want >= %s", i, d, interval-3*time.Millisecond)
				}
			}
			if keepalives[len(keepalives)-1].At >= ttft+interval {
				t.Errorf("last keepalive at %s, beyond TTFT %s", keepalives[len(keepalives)-1].At, ttft)
			}
			text := eventsOfKind(rec, "text")
			if len(text) == 0 || text[0].At < ttft-25*time.Millisecond {
				t.Errorf("first text event %v, want delayed by TTFT %s", text, ttft)
			}
			for _, ka := range keepalives {
				assertKeepaliveWire(t, sf.path, ka.Wire)
			}
		})
	}
}

func assertKeepaliveWire(t *testing.T, path string, wire string) {
	t.Helper()
	switch path {
	case "/v1/messages":
		events, err := parseSSE([]byte(wire))
		if err != nil {
			t.Fatalf("parse ping: %v", err)
		}
		if len(events) != 1 || events[0].Comment || events[0].Name != "ping" {
			t.Fatalf("anthropic keepalive = %#v, want event: ping", events)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(events[0].Data), &obj); err != nil {
			t.Fatalf("ping data: %v", err)
		}
		if strAt(t, obj, "type") != "ping" {
			t.Errorf("ping data type = %q", obj["type"])
		}
	case "/v1/chat/completions", "/v1/responses":
		if !strings.HasPrefix(wire, ":") {
			t.Fatalf("openai keepalive = %q, want an SSE comment line", wire)
		}
		if strings.Contains(wire, "data:") || strings.Contains(wire, "event:") {
			t.Fatalf("keepalive uses non-comment framing: %q", wire)
		}
		events, err := parseSSE([]byte(wire))
		if err != nil {
			t.Fatalf("parse keepalive: %v", err)
		}
		if len(events) != 1 || !events[0].Comment {
			t.Fatalf("keepalive parsed as %#v, want one comment", events)
		}
	case "/api/chat":
		lines, err := parseNDJSON([]byte(wire))
		if err != nil {
			t.Fatalf("ollama keepalive is not valid NDJSON: %v (%q)", err, wire)
		}
		if len(lines) != 1 {
			t.Fatalf("ollama keepalive lines = %d, want 1", len(lines))
		}
		line := lines[0]
		msg := objAt(t, line, "message")
		if strAt(t, msg, "role") != "assistant" || strAt(t, msg, "content") != "" {
			t.Errorf("ollama keepalive message = %#v", msg)
		}
		if done, _ := line["done"].(bool); done {
			t.Errorf("ollama keepalive must not terminate the stream")
		}
	}
}

func TestClientDisconnectAndReconnect(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 40 * time.Millisecond
		c.TTFT = 0
	})
	const model = "gpt-5/slow_text"
	ctx, cancel := context.WithCancel(context.Background())
	req := sim.request("/v1/chat/completions", model, nil, nil).WithContext(ctx)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		cancel()
		t.Fatalf("read first line: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	rec := sim.waitRecord(func(r Record) bool {
		return r.Model == model && r.DisconnectedAt != nil
	}, 3*time.Second)
	if rec.FinalStatus != http.StatusOK {
		t.Errorf("final status = %d, want 200", rec.FinalStatus)
	}
	if rec.DisconnectedAt.Before(rec.StartedAt) {
		t.Errorf("DisconnectedAt %s before StartedAt %s", rec.DisconnectedAt, rec.StartedAt)
	}
	if countKind(rec, "done") != 0 {
		t.Errorf("disconnected stream recorded a terminal done event")
	}
	if got := countKind(rec, "text"); got >= len(slowTextTokens) {
		t.Errorf("disconnected stream completed all %d text deltas", got)
	}

	// Reconnect (a fresh request) completes normally on the same server.
	_, raw := sim.post("/v1/chat/completions", "gpt-5/short", nil, nil)
	if err := validateChatStream(raw); err != nil {
		t.Fatalf("post-disconnect stream invalid: %v", err)
	}
	recs := sim.records()
	last := recs[len(recs)-1]
	if last.Model != "gpt-5/short" || last.DisconnectedAt != nil || countKind(last, "done") != 1 {
		t.Errorf("reconnect record = %+v", last)
	}
}

func TestClientDisconnectDuringLongTTFT(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.TTFT = 5 * time.Second
		c.KeepaliveInterval = 0
	})
	ctx, cancel := context.WithCancel(context.Background())
	req := sim.request("/v1/messages", "claude-sonnet-5/long_ttft", nil, nil).WithContext(ctx)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("request: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	_ = resp.Body.Close()

	rec := sim.waitRecord(func(r Record) bool {
		return r.Scenario == ScenarioLongTTFT && r.DisconnectedAt != nil
	}, 3*time.Second)
	if rec.FinalStatus != http.StatusOK {
		t.Errorf("final status = %d, want 200", rec.FinalStatus)
	}
	if countKind(rec, "text") != 0 {
		t.Errorf("disconnect during TTFT still emitted text")
	}
	if countKind(rec, "open") != 1 {
		t.Errorf("expected opening event before disconnect, got kinds %v", kinds(rec))
	}
}

func TestValidatorNegativeControls(t *testing.T) {
	sim := newTestSim(t, func(c *Config) {
		c.InterToken = 0
		c.TTFT = 0
	})
	replacements := map[string][2]string{
		"/v1/messages":         {"event: message_start", "event: message_bogus"},
		"/v1/chat/completions": {"data: [DONE]", `data: {"choices":[]}`},
		"/v1/responses":        {"event: response.created", "event: response.bogus"},
		"/api/chat":            {`"done":true`, `"done":false`},
	}
	for _, sf := range streamSurfaces {
		t.Run(sf.name, func(t *testing.T) {
			model := modelFor(sf.path, ScenarioShort)
			_, raw := sim.post(sf.path, model, nil, nil)
			if err := validateForPath(sf.path, raw); err != nil {
				t.Fatalf("valid stream failed validation: %v", err)
			}

			truncated := truncateToBeforeTerminal(sf.path, raw)
			if err := validateForPath(sf.path, truncated); err == nil {
				t.Errorf("truncated stream (%q) passed the validator", truncated)
			}

			rep := replacements[sf.path]
			if !strings.Contains(string(raw), rep[0]) {
				t.Fatalf("fixture stream missing %q", rep[0])
			}
			wrong := []byte(strings.Replace(string(raw), rep[0], rep[1], 1))
			if err := validateForPath(sf.path, wrong); err == nil {
				t.Errorf("wrong-shaped stream passed the validator (replaced %q)", rep[0])
			}
			malformed := []byte(string(raw) + "data: {broken\n\n")
			if err := validateForPath(sf.path, malformed); err == nil {
				t.Errorf("malformed trailing frame passed the validator")
			}
		})
	}
}
