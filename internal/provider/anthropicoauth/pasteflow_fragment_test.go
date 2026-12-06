// The paste flow accepts the FULL callback URL — and the project's own
// research notes describe the callback as `code#state` (the fragment form
// carries the values, not the query). Both spellings must yield the code.
package anthropicoauth

import "testing"

func TestParseCallback_FragmentAndFragmentURL(t *testing.T) {
	t.Setenv("PROXYLLM_ALLOW_PRIVATE_PROVIDER_URLS", "1")
	const code = "the-code-X9"
	const state = "the-state-77"

	// query form: ?code=…&state=… (works today — the regression anchor).
	if got, st, err := parseCallbackInput("http://localhost:53692/callback?code=" + code + "&state=" + state); err != nil || got != code || st != state {
		t.Fatalf("query form: code=%q state=%q err=%v", got, st, err)
	}
	// fragment form, bare: code#state (the documented spelling).
	if got, st, err := parseCallbackInput(code + "#" + state); err != nil || got != code || st != state {
		t.Fatalf("fragment form: code=%q state=%q err=%v", got, st, err)
	}
	// fragment form, full URL: the browser shows the callback with the
	// values AFTER the '#', which the query parser never sees.
	if got, st, err := parseCallbackInput("http://localhost:53692/callback#" + code + "#" + state); err != nil || got != code || st != state {
		t.Fatalf("fragment URL: code=%q state=%q err=%v", got, st, err)
	}
	// a fragment that carries query-shaped pairs must parse too
	if got, st, err := parseCallbackInput("http://localhost:53692/callback#?code=" + code + "&state=" + state); err != nil || got != code || st != state {
		t.Fatalf("fragment query form: code=%q state=%q err=%v", got, st, err)
	}
}
