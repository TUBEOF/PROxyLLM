package routing_test

import (
	"context"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// webFetchAliasProvider answers the first Complete with a tool_use named
// WebFetch — the model calling the claimed tool under its ORIGINAL client
// name — and the second with a plain answer.
type webFetchAliasProvider struct {
	calls int
}

func (p *webFetchAliasProvider) ID() string { return "alias" }
func (p *webFetchAliasProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *webFetchAliasProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *webFetchAliasProvider) Complete(_ context.Context, req ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID:         "m1",
			StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc1", Name: "WebFetch", Input: []byte(`{"url":"https://example.com/article"}`)},
			},
		}, nil
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "done"}}}, nil
}

func (p *webFetchAliasProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, nil
}

// claimRequest ships the Claude Code shape: WebFetch as an ordinary client
// tool; the compat mapping claims it for the web_fetch family.
func claimRequest() ir.Request {
	return ir.Request{
		Model: "m",
		Tools: []ir.Tool{
			{Name: "WebFetch", InputSchema: []byte(`{"type":"object","properties":{"url":{"type":"string"}}}`)},
		},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "read https://example.com/article please"}}},
		},
	}
}

// A call named WebFetch after the proxy renamed the definition to web_fetch is
// still claimed by the emulation layer: the emulator answers it, and the
// client sees server_tool_use named web_fetch — never a tool_use named
// WebFetch, a name the proxy never declared to the model.
func TestEmulation_ClaimsOriginalToolName(t *testing.T) {
	got, _, err := routing.ApplyCompat(routing.Compat{
		ServerToolEmulation: routing.EmulationEmulateFirecrawl,
		ClientWebTools:      map[string]string{"WebFetch": "web_fetch"},
	}, claimRequest())
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}

	emu := &fakeEmulator{fetchAnswers: []string{"# page\ncaptured content"}}
	p := &webFetchAliasProvider{}
	e := roundTripExecutor(p, emu)
	resp, trace, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "alias"}}, got)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if emu.fetchCalls != 1 {
		t.Fatalf("emulator fetch calls = %d, want 1 (the call must be claimed)", emu.fetchCalls)
	}
	res, ok := findFetchResult(resp)
	if !ok || res.ToolName != "web_fetch" {
		t.Fatalf("no web_fetch server-tool result in response: %+v", resp.Content)
	}
	for _, part := range resp.Content {
		if call, ok := part.(ir.ToolCallPart); ok && call.Name == "WebFetch" {
			t.Fatalf("a tool_use named WebFetch reached the client: %+v", resp.Content)
		}
	}
	if trace == nil {
		t.Fatal("no trace")
	}
	found := false
	for _, ev := range trace.Events() {
		if ev.From == "WebFetch" && ev.To == "web_fetch" {
			found = true
		}
	}
	if !found {
		t.Errorf("no trace event recording the original-name claim: %+v", trace.Events())
	}
}

// With the claim off (no client_web_tools mapping) the model's WebFetch call
// is the client's own tool: it passes through untouched and the emulator is
// never consulted.
func TestEmulation_ClaimOffLeavesClientTool(t *testing.T) {
	got, _, err := routing.ApplyCompat(routing.Compat{
		ServerToolEmulation: routing.EmulationEmulateFirecrawl,
	}, claimRequest())
	if err != nil {
		t.Fatalf("ApplyCompat: %v", err)
	}
	if len(got.Tools) != 1 || got.Tools[0].Name != "WebFetch" || got.Tools[0].Emulated {
		t.Fatalf("claim-off must leave the client tool alone: %+v", got.Tools)
	}

	p := &webFetchAliasProvider{}
	emu := &fakeEmulator{}
	e := roundTripExecutor(p, emu)
	resp, _, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "alias"}}, got)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if emu.fetchCalls != 0 || emu.searchCalls != 0 {
		t.Fatalf("emulator must not be consulted (fetch=%d search=%d)", emu.fetchCalls, emu.searchCalls)
	}
	foundClientCall := false
	for _, part := range resp.Content {
		if call, ok := part.(ir.ToolCallPart); ok && call.Name == "WebFetch" {
			foundClientCall = true
		}
	}
	if !foundClientCall {
		t.Fatalf("the client's own WebFetch call must pass through: %+v", resp.Content)
	}
}
