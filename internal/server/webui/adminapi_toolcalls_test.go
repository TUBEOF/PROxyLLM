package webui

import (
	"context"
	"net/http"
	"testing"

	"github.com/tubeof/proxyllm/internal/storage"
)

// The statistic counts successful and failed emulated web-tool calls per
// account (the Quota card's calls line): two successes and one failure land
// on the account, and nothing is attributed to a "without provider" bucket
// when every row names an account.
func TestAccountUsage_WebToolCallCounts(t *testing.T) {
	e, _ := newUsageEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()
	if err := e.api.store.EnsureProvider(ctx, "fc1", "firecrawl", "Firecrawl key 1"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// Two successful calls and one failed one (the row's detail begins with
	// "error" — the failed-call contract).
	ops := []storage.ChildLog{
		{Kind: "emulated_tool", ProviderID: "fc1", ToRef: "web_fetch", TS: 1, Detail: "fetched https://example.test/a"},
		{Kind: "emulated_tool", ProviderID: "fc1", ToRef: "web_fetch", TS: 2, Detail: "fetched https://example.test/b"},
		{Kind: "emulated_tool", ProviderID: "fc1", ToRef: "web_fetch", TS: 3, Detail: "error unavailable: emulator fetch failed (tried accounts: fc1): refused"},
	}
	if _, err := e.api.store.InsertChildLogs(ctx, 7, ops); err != nil {
		t.Fatalf("seed child rows: %v", err)
	}

	w := e.authedCall(t, http.MethodGet, "/api/admin/accounts/usage", "", s)
	assertStatus(t, w, http.StatusOK, "accounts usage")
	var got struct {
		Accounts []accountUsageDTO `json:"accounts"`
	}
	decodeJSON(t, w, &got)
	var fc *accountUsageDTO
	for i := range got.Accounts {
		if got.Accounts[i].AccountID == "fc1" {
			fc = &got.Accounts[i]
		}
	}
	if fc == nil {
		t.Fatalf("firecrawl account missing from the usage list: %+v", got.Accounts)
	}
	if fc.ToolCalls == nil || fc.ToolCalls.OK != 2 || fc.ToolCalls.Failed != 1 {
		t.Fatalf("tool calls = %+v, want ok:2 failed:1", fc.ToolCalls)
	}
}

// An account without recorded web-tool calls carries no counts at all — the
// card shows no invented zero pair.
func TestAccountUsage_NoToolCallsNoCounts(t *testing.T) {
	e, _ := newUsageEnv(t)
	s := e.bootstrap(t, "admin")
	ctx := context.Background()
	if err := e.api.store.EnsureProvider(ctx, "fc2", "firecrawl", "Firecrawl key 2"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	w := e.authedCall(t, http.MethodGet, "/api/admin/accounts/usage", "", s)
	assertStatus(t, w, http.StatusOK, "accounts usage")
	var got struct {
		Accounts []accountUsageDTO `json:"accounts"`
	}
	decodeJSON(t, w, &got)
	for _, a := range got.Accounts {
		if a.AccountID == "fc2" && a.ToolCalls != nil {
			t.Fatalf("tool calls on a silent account: %+v", a.ToolCalls)
		}
	}
}
