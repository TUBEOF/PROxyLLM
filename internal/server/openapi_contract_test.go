package server

// The OpenAPI file and the admin API doc must agree with the routes the
// server actually serves — in both directions:
//   - every documented route is PROBED against the real muxes (the client
//     routes against httpapi.New's mux, the admin routes against
//     NewAdminAPI(...).Handler()), so a deleted or renamed registration
//     fails even when no source text moved;
//   - every registration the two mux constructors make appears in
//     docs/api/openapi.json (client routes) or docs/api/admin.md (admin
//     routes), so a documentation line removed or a registration left out
//     fails too.
//
// The route list therefore comes from the SERVING layer, not from the prose
// of any other file. (net/http's ServeMux exposes no pattern enumeration, so
// the registered→documented direction reads only the two constructor sites
// plus server.go's own three declarations — nothing else.)

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/server/httpapi"
	"github.com/tubeof/proxyllm/internal/server/webui"
)

// routeDecl matches a Go 1.22 method-qualified registration:
// mux.Handle("GET /api/admin/x", …) / mux.HandleFunc("POST /v1/…", …).
// The prefix handlers in server.go carry no method and are resolved through
// httpapi.go, so they are intentionally not matched.
var routeDecl = regexp.MustCompile(`\.(?:Handle|HandleFunc)\(\s*"([A-Z]+) ([^"]+)"`)

// undocumentedRoutes are registered but deliberately absent from
// docs/api/openapi.json, each for the reason in docs/api/README.md.
var undocumentedRoutes = map[string]string{
	"GET /v1/responses": "WebSocket upgrade; the POST entry documents the contract",
	"GET /healthz":      "process liveness probe, not part of the client API",
}

// registrationSites are the ONLY places route patterns are written: the two
// mux constructors and server.go's own mount points.
var registrationSites = []string{"httpapi/httpapi.go", "webui/adminapi.go", "server.go"}

func registeredRoutes(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, file := range registrationSites {
		data, err := os.ReadFile(file) //nolint:gosec // repo-relative paths from a fixed list
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		for _, m := range routeDecl.FindAllStringSubmatch(string(data), -1) {
			out[m[1]+" "+m[2]] = file
		}
	}
	return out
}

// liveMuxes builds the two real dispatchers with zero dependencies — enough
// to register patterns; probe() only ever matches patterns, never runs a
// handler.
func liveMuxes(t *testing.T) (client, admin http.Handler) {
	t.Helper()
	return httpapi.New(httpapi.Params{}).Handler,
		webui.NewAdminAPI(webui.AdminParams{}).Handler()
}

// probe reports whether a mux has a pattern matching the given request (a
// miss answers the NotFoundHandler with an empty pattern).
func probe(t *testing.T, h http.Handler, method, target string) bool {
	t.Helper()
	mux, ok := h.(*http.ServeMux)
	if !ok {
		t.Fatalf("probe expected *http.ServeMux, got %T", h)
	}
	req := httptest.NewRequest(method, target, nil)
	_, pat := mux.Handler(req)
	return pat != ""
}

func documentedOpenAPIRoutes(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("../../docs/api/openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse openapi.json: %v", err)
	}
	out := map[string]bool{}
	for path, ops := range doc.Paths {
		for method := range ops {
			out[strings.ToUpper(method)+" "+path] = true
		}
	}
	return out
}

// documentedAdminRoutes reads docs/api/admin.md's route mentions: the
// route tables (`| `METHOD /rel` | …`) and the prose sections that name
// routes inline (“ `GET /overview` — … “). The path is relative to
// /api/admin; a query string does not count as path shape.
var adminRouteRow = regexp.MustCompile("`(GET|POST|PUT|DELETE|PATCH) /([^`\n]+)`")

func documentedAdminRoutes(t *testing.T, subresources map[string]bool) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("../../docs/api/admin.md")
	if err != nil {
		t.Fatalf("read admin.md: %v", err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		for _, m := range adminRouteRow.FindAllStringSubmatch(line, -1) {
			path := m[2]
			if i := strings.IndexByte(path, '?'); i >= 0 {
				path = path[:i]
			}
			first, _, _ := strings.Cut(path, "/")
			if !subresources[first] {
				// The prose names upstream endpoints too (a Firecrawl or
				// Ollama path quoted as an example) — only a mention whose
				// first segment matches a mounted admin subresource is a
				// route of THIS surface.
				continue
			}
			out[m[1]+" /api/admin/"+path] = true
		}
	}
	return out
}

// normalizeWildcard folds the two spellings of a catch-all segment so the
// doc's {id...} and the mux's {id} compare equal.
func normalizeKey(k string) string {
	return strings.ReplaceAll(strings.ReplaceAll(k, "...", ""), " ", " ")
}

func TestOpenAPIContract_MatchesRegisteredRoutes(t *testing.T) {
	registered := registeredRoutes(t)

	clientMux, adminMux := liveMuxes(t)

	// --- documented ⊆ registered (probed against the live muxes) ---
	for key := range documentedOpenAPIRoutes(t) {
		if strings.Contains(key, "/api/admin/") {
			continue // admin routes are documented in admin.md, not the OpenAPI file
		}
		method, path, _ := strings.Cut(key, " ")
		if !probe(t, clientMux, method, path) {
			t.Errorf("documented in openapi.json but not served: %s", key)
		}
	}
	adminSubs := map[string]bool{}
	for key := range registered {
		if strings.Contains(key, "/api/admin/") {
			adminSubs[strings.SplitN(strings.TrimPrefix(strings.SplitN(key, " ", 2)[1], "/api/admin/"), "/", 2)[0]] = true
		}
	}
	for key := range documentedAdminRoutes(t, adminSubs) {
		method, path, _ := strings.Cut(key, " ")
		if !probe(t, adminMux, method, path) {
			t.Errorf("documented in admin.md but not served: %s", key)
		}
	}

	// --- registered ⊆ documented ---
	documentedOpen := map[string]bool{}
	for key := range documentedOpenAPIRoutes(t) {
		documentedOpen[normalizeKey(key)] = true
	}
	documentedAdmin := map[string]bool{}
	for key := range documentedAdminRoutes(t, adminSubs) {
		documentedAdmin[normalizeKey(key)] = true
	}
	var drift []string
	for key := range registered {
		normalized := normalizeKey(key)
		if strings.Contains(key, "/api/admin/") {
			if !documentedAdmin[normalized] {
				drift = append(drift, "registered but not in admin.md: "+key)
			}
			continue
		}
		if documentedOpen[normalized] {
			continue
		}
		if _, ok := undocumentedRoutes[key]; ok {
			continue
		}
		drift = append(drift, "registered but not in openapi.json: "+key+" ("+registered[key]+")")
	}
	for key := range undocumentedRoutes {
		if _, ok := registered[key]; !ok {
			drift = append(drift, "stale exception, not registered: "+key)
		}
	}
	sort.Strings(drift)
	for _, d := range drift {
		t.Error(d)
	}
}
