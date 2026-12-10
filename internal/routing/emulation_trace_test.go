package routing_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/provider"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/translate/ir"
)

// searchCallProvider answers the first Complete with a web_search tool call
// and the second with a plain answer.
type searchCallProvider struct{ calls int }

func (p *searchCallProvider) ID() string { return "traceprov" }
func (p *searchCallProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *searchCallProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *searchCallProvider) Complete(_ context.Context, req ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID: "m1", StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc1", Name: "web_search", Input: []byte(`{"query":"go release notes"}`)},
			},
		}, nil
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "done"}}}, nil
}

func (p *searchCallProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, nil
}

// A single (non-pool) emulator is the wiring's ENV-Firecrawl path: the trace
// must name that fixed identity, so every emulated-tool log row names where
// the call went — an empty provider column on a successful call hides it.
func TestEmulatedToolTrace_SingleEmulatorNamesProvider(t *testing.T) {
	e := roundTripExecutor(&searchCallProvider{},
		&fakeEmulator{searchAnswers: []string{`[{"url":"https://x.example/a","title":"A"}]`}})
	req := ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Name: "web_search", ServerTool: &ir.ServerToolConfig{MaxUses: 5}, Emulated: true}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "search for go release notes"}}},
		},
	}
	_, trace, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "traceprov"}}, req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	found := false
	for _, ev := range trace.Events() {
		if ev.Type == "emulated_tool" && ev.To == "web_search" {
			found = true
			if ev.ProviderID != "env-firecrawl" {
				t.Fatalf("single-emulator row must name the fixed env identity, got provider %q (detail %q)", ev.ProviderID, ev.Reason)
			}
		}
	}
	if !found {
		t.Fatal("no emulated_tool event for the web_search call")
	}
}

// failFetchEmulator fails every fetch: the pool walk exhausts.
type failFetchEmulator struct{}

func (failFetchEmulator) Search(ctx context.Context, query string, st ir.ServerToolConfig) ([]ir.WebSearchResultItem, error) {
	return nil, nil
}
func (failFetchEmulator) Fetch(ctx context.Context, url string, st ir.ServerToolConfig) (*ir.WebFetchContent, error) {
	return nil, errors.New("connection refused")
}

// fetchCallProvider answers the first Complete with a web_fetch call whose URL
// sits in the prior context, then a final answer.
type fetchCallProvider struct{ calls int }

func (p *fetchCallProvider) ID() string { return "traceprov2" }
func (p *fetchCallProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Tools: true}
}
func (p *fetchCallProvider) RefreshCredentials(_ context.Context) error { return nil }

func (p *fetchCallProvider) Complete(_ context.Context, req ir.Request) (ir.Response, error) {
	p.calls++
	if p.calls == 1 {
		return ir.Response{
			ID: "m1", StopReason: ir.StopToolUse,
			Content: []ir.Part{
				ir.ToolCallPart{ID: "tc2", Name: "web_fetch", Input: []byte(`{"url":"https://example.com/docs"}`)},
			},
		}, nil
	}
	return ir.Response{ID: "m2", StopReason: ir.StopEndTurn, Content: []ir.Part{ir.TextPart{Text: "cannot read it"}}}, nil
}

func (p *fetchCallProvider) Stream(ctx context.Context, req ir.Request) (<-chan ir.StreamEvent, func(), error) {
	return nil, func() {}, nil
}

// A failed web-tool call must name the accounts it tried in the row's text:
// the operator reads the failure off the log line, not off scattered
// attempt rows only.
func TestEmulatedToolTrace_FailureNamesTriedAccounts(t *testing.T) {
	pool := routing.NewEmulatorPoolEntries(nil,
		[]routing.EmulatorEntry{{ID: "acct1", Emulator: failFetchEmulator{}}})
	e := roundTripExecutor(&fetchCallProvider{}, pool)
	req := ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Name: "web_fetch", ServerTool: &ir.ServerToolConfig{MaxUses: 5}, Emulated: true}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "read https://example.com/docs please"}}},
		},
	}
	_, trace, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "traceprov2"}}, req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	found := false
	for _, ev := range trace.Events() {
		if ev.Type == "emulated_tool" && ev.To == "web_fetch" && strings.HasPrefix(ev.Reason, "error") {
			found = true
			if !strings.Contains(ev.Reason, "acct1") {
				t.Fatalf("failure row must name the tried account, got detail %q", ev.Reason)
			}
		}
	}
	if !found {
		t.Fatal("no error-prefixed emulated_tool row for the failed fetch")
	}
}

// An all-empty walk is a failed fetch (url_not_accessible) whose row names the
// accounts it tried.
func TestEmulatedToolTrace_EmptyFetchNamesTriedAccounts(t *testing.T) {
	pool := routing.NewEmulatorPoolEntries(nil,
		[]routing.EmulatorEntry{{ID: "acct2", Emulator: &fakeEmulator{}}})
	e := roundTripExecutor(&fetchCallProvider{}, pool)
	req := ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Name: "web_fetch", ServerTool: &ir.ServerToolConfig{MaxUses: 5}, Emulated: true}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{ir.TextPart{Text: "read https://example.com/docs please"}}},
		},
	}
	_, trace, err := e.Execute(context.Background(), []routing.ChainEntry{{ProviderID: "traceprov2"}}, req)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	found := false
	for _, ev := range trace.Events() {
		if ev.Type == "emulated_tool" && ev.To == "web_fetch" && strings.HasPrefix(ev.Reason, "error") {
			found = true
			if !strings.Contains(ev.Reason, "acct2") {
				t.Fatalf("empty-fetch failure row must name the tried account, got detail %q", ev.Reason)
			}
		}
	}
	if !found {
		t.Fatal("no error row for the all-empty fetch walk")
	}
}
