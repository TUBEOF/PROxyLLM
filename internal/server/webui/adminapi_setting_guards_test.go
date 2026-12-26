// Settings and rules: three guards that keep handwritten API writes from
// corrupting typed state the console owns.
//   - the generic settings PUT refuses the TYPED keys (provider_type_settings,
//     routing_strategy, the fallback lists, model_sync_*, onboarding_state,
//     account_usage:*, risk_ack:*): those state shapes have their own write
//     paths with their own validation and reload hooks.
//   - a chain entry naming a web-tool account by ID is refused, as the
//     type-name form already is: an emulator backend can never serve a chat
//     chain entry.
//   - onboarding rejects a malformed body with 400 + a body, not an empty
//     200.
package webui

import (
	"net/http"
	"testing"
)

func TestPutSetting_TypedKeysAreRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	for _, key := range []string{
		"provider_type_settings", "routing_strategy", "vision_fallback",
		"model_sync_enabled", "onboarding_state", "account_usage:acc-x", "risk_ack:firecrawl",
		"request_log_retention_days", "request_payload_retention_days", "request_logging_enabled",
	} {
		w := e.authedCall(t, http.MethodPut, "/api/admin/settings",
			`{"key":"`+key+`","value":"garbage"}`, s)
		if w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s: status = %d, want 400", key, w.Code)
		}
	}
	// The plain keys stay writable.
	w := e.authedCall(t, http.MethodPut, "/api/admin/settings",
		`{"key":"model_aliases","value":"{}"}`, s)
	assertStatus(t, w, http.StatusOK, "plain settings key")
}

func TestDeleteSetting_TypedKeysAreRefused(t *testing.T) {
	e := newAdminEnv(t)
	s := e.bootstrap(t, "operator")
	// Dismiss the wizard like an operator would, then try to delete the
	// state out from under it via the handwritten KV route.
	w := e.authedCall(t, http.MethodPut, "/api/admin/onboarding", `{"dismissed":true}`, s)
	assertStatus(t, w, http.StatusOK, "dismiss wizard")
	for _, key := range []string{
		"provider_type_settings", "routing_strategy", "onboarding_state",
		"model_sync_enabled", "account_usage:acc-x", "risk_ack:firecrawl",
	} {
		w := e.authedCall(t, http.MethodDelete, "/api/admin/settings/"+key, "", s)
		if w.Code != http.StatusBadRequest {
			t.Errorf("DELETE %s: status = %d, want 400", key, w.Code)
		}
	}
	// The delete was refused, so the dismissed state survived: the wizard
	// must not re-open at the next sign-in.
	w = e.authedCall(t, http.MethodGet, "/api/admin/onboarding", "", s)
	assertStatus(t, w, http.StatusOK, "onboarding status")
	var resp onboardingResponseDTO
	decodeJSON(t, w, &resp)
	if !resp.HasState || !resp.State.Dismissed {
		t.Fatalf("onboarding state = %+v (has_state=%v); a dismissed setup was deleted", resp.State, resp.HasState)
	}
	if resp.NeedsSetup {
		t.Fatal("needs_setup = true after dismissing; the wizard reopened")
	}
}

func TestValidateChain_WebToolAccountIDRefused(t *testing.T) {
	env := newAdminEnv(t)
	s := env.bootstrap(t, "operator")
	env.authedCall(t, http.MethodPost, "/api/admin/provider-types/firecrawl/accounts",
		`{"name":"Crawler","api_key":"fc-x"}`, s)
	w := env.authedCall(t, http.MethodGet, "/api/admin/providers", "", s)
	assertStatus(t, w, http.StatusOK, "list providers")
	_ = w

	w = env.authedCall(t, http.MethodGet, "/api/admin/provider-types/firecrawl", "", s)
	assertStatus(t, w, http.StatusOK, "type detail")
	var detail struct {
		Accounts []struct {
			ID string `json:"id"`
		} `json:"accounts"`
	}
	decodeJSON(t, w, &detail)
	if len(detail.Accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(detail.Accounts))
	}
	id := detail.Accounts[0].ID

	w = env.authedCall(t, http.MethodPut, "/api/admin/routing/r1",
		`{"match_model":"m","chain":["`+id+`"],"priority":1,"enabled":true,"strategy":""}`, s)
	assertStatus(t, w, http.StatusBadRequest, "chain entry naming a web-tool account")
}

func TestPutOnboarding_MalformedBodyIs400(t *testing.T) {
	env := newAdminEnv(t)
	s := env.bootstrap(t, "operator")
	w := env.authedCall(t, http.MethodPut, "/api/admin/onboarding", `{invalid json`, s)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
	}
	if w.Body.Len() == 0 {
		t.Fatal("400 with an empty body")
	}
}
