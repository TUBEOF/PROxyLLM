// The account EDIT path behaves like the create path (ADR-009 decision 1):
//   - the console edit form always sends config:{} (name / credential /
//     cookie are its fields), so an edit that would write that blob as the
//     full config must KEEP the stored one — and validation must run on the
//     MERGED config (type settings overlaid), not the bare request blob.
//   - a usage-cookie refusal happens before ANY write: an account plus key
//     must never be persisted when the answer is 400.
package webui

import (
	"encoding/json"
	"net/http"
	"testing"
)

func seedAccount(t *testing.T, e *adminEnv, s loginState, typ, body string) string {
	t.Helper()
	w := e.authedCall(t, http.MethodPost, "/api/admin/provider-types/"+typ+"/accounts", body, s)
	assertStatus(t, w, http.StatusOK, "create account")
	var created struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	decodeJSON(t, w, &created)
	return created.Account.ID
}

func TestPutProvider_EditWithEmptyConfigKeepsTheStoredConfig(t *testing.T) {
	// The SSRF guard resolves every URL; a test URL would need live DNS.
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	id := seedAccount(t, e, s, "anthropic",
		`{"name":"A","api_key":"sk-ant","config":{"base_url":"https://relay.example.com"}}`)

	// The console edit form's body: type + name, empty config.
	w := e.authedCall(t, http.MethodPut, "/api/admin/providers/"+id,
		`{"type":"anthropic","name":"Renamed","config":{}}`, s)
	assertStatus(t, w, http.StatusOK, "edit with empty config keeps the stored one")

	w = e.authedCall(t, http.MethodGet, "/api/admin/providers", "", s)
	assertStatus(t, w, http.StatusOK, "list providers")
	var list struct {
		Providers []struct {
			ID     string          `json:"id"`
			Name   string          `json:"name"`
			Config json.RawMessage `json:"config"`
		} `json:"providers"`
	}
	decodeJSON(t, w, &list)
	for _, p := range list.Providers {
		if p.ID != id {
			continue
		}
		if p.Name != "Renamed" {
			t.Errorf("name = %q, want Renamed", p.Name)
		}
		if !jsonConfigHas(p.Config, "base_url") {
			t.Errorf("config = %s, want the stored base_url kept", p.Config)
		}
	}
}

func TestPutProvider_EditValidatesTheMergedConfig(t *testing.T) {
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	// The issuer lives in the TYPE settings; the account carries no config.
	w := e.authedCall(t, http.MethodPut, "/api/admin/provider-types/codex-oauth/settings",
		`{"settings":{"issuer":"https://auth.example.com"}}`, s)
	assertStatus(t, w, http.StatusOK, "type settings")
	id := seedAccount(t, e, s, "codex-oauth", `{"name":"Work"}`)

	w = e.authedCall(t, http.MethodPut, "/api/admin/providers/"+id,
		`{"type":"codex-oauth","name":"Renamed","config":{}}`, s)
	assertStatus(t, w, http.StatusOK, "edit validates against the merged config (issuer from type settings)")
}

func TestPostAccount_UsageCookieRefusalWritesNothing(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	w := e.authedCall(t, http.MethodPost, "/api/admin/provider-types/firecrawl/accounts",
		`{"name":"Crawler","api_key":"fc-x","usage_cookie":"sess-2"}`, s)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}

	w = e.authedCall(t, http.MethodGet, "/api/admin/providers", "", s)
	assertStatus(t, w, http.StatusOK, "list providers")
	var list struct {
		Providers []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"providers"`
	}
	decodeJSON(t, w, &list)
	for _, p := range list.Providers {
		if p.Type == "firecrawl" {
			t.Errorf("refused account persisted: %+v", p)
		}
	}
	w = e.authedCall(t, http.MethodGet, "/api/admin/provider-types/firecrawl", "", s)
	assertStatus(t, w, http.StatusOK, "type detail")
}

// jsonConfigHas reports whether the stored blob carries the key.
func jsonConfigHas(raw json.RawMessage, key string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}
