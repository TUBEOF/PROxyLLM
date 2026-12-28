package httpapi

// Same-protocol Anthropic requests carry output_config.effort in the raw
// passthrough. The compatibility fit must rewrite that effort to the
// effective value (or remove it when cleared) so the upstream Anthropic wire
// never sees the pre-fit effort. Driven through the full client → compat →
// Anthropic-wire provider path.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	provideranthropic "github.com/tubeof/proxyllm/internal/provider/anthropic"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
)

func TestMessages_SameProtocolAnthropicOutputConfigEffortFitted(t *testing.T) {
	upstreamBody := make(chan string, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		upstreamBody <- string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(golden(t, "anthropic/message-response.json"))
	}))
	t.Cleanup(upstream.Close)

	e := newEnvFull(t, nil, 0, []provider.Provider{
		provideranthropic.New("sim-anth", upstream.URL, "sim-key", provider.Capabilities{
			Streaming: true, Tools: true, Thinking: true,
		}),
	}, routing.Rule{
		MatchModel: "claude-sonnet-4-6",
		Chain:      []string{"sim-anth"},
		Priority:   100,
		Enabled:    true,
	})
	ctx := context.Background()
	if err := e.store.EnsureProvider(ctx, "sim-anth", "anthropic", "Sim Anthropic"); err != nil {
		t.Fatalf("ensure provider: %v", err)
	}
	if err := e.store.PutModel(ctx, storage.Model{
		ID:           "claude-sonnet-4-6",
		ProviderID:   "sim-anth",
		Name:         "claude-sonnet-4-6",
		Capabilities: json.RawMessage(`{"streaming":true,"tools":true,"thinking":true}`),
	}); err != nil {
		t.Fatalf("seed model: %v", err)
	}

	const base = `{"model":"claude-sonnet-4-6","max_tokens":%s,` +
		`"thinking":{"type":"adaptive","display":"updates"},` +
		`"output_config":{"effort":"high"},` +
		`"messages":[{"role":"user","content":"hi"}]}`

	cases := []struct {
		name       string
		maxTokens  string
		wantEffort string
		wantThink  int
	}{
		{name: "high lowered to low at 4096", maxTokens: "4096", wantEffort: "low", wantThink: 2048},
		{name: "high lowered to minimal maps to Anthropic low at 1500", maxTokens: "1500", wantEffort: "low", wantThink: 0},
		{name: "cleared at 1024 removes output_config.effort", maxTokens: "1024", wantEffort: "", wantThink: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := strings.Replace(base, "%s", tc.maxTokens, 1)
			status, body := e.postAnthropic(t, "/v1/messages", reqBody)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", status, body)
			}
			got := <-upstreamBody
			var wire struct {
				MaxTokens    int `json:"max_tokens"`
				OutputConfig *struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
				Thinking *struct {
					BudgetTokens int `json:"budget_tokens"`
				} `json:"thinking"`
			}
			if err := json.Unmarshal([]byte(got), &wire); err != nil {
				t.Fatalf("upstream body not JSON: %v (%s)", err, got)
			}
			gotEffort := ""
			if wire.OutputConfig != nil {
				gotEffort = wire.OutputConfig.Effort
			}
			if gotEffort != tc.wantEffort {
				t.Errorf("upstream output_config.effort = %q, want %q (body %s)", gotEffort, tc.wantEffort, got)
			}
			gotThink := 0
			if wire.Thinking != nil {
				gotThink = wire.Thinking.BudgetTokens
			}
			if gotThink != tc.wantThink {
				t.Errorf("upstream thinking budget = %d, want %d (body %s)", gotThink, tc.wantThink, got)
			}
		})
	}
}
