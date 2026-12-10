package server

// The OpenAPI file only guards itself (scripts/check-openapi-contract.sh
// compares the working copy to origin/main). Nothing checked it against the
// routes the server actually registers, so a new route or a deleted
// registration stayed green. This test compares both directions.

import (
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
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

func registeredRoutes(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, file := range []string{"httpapi/httpapi.go", "webui/adminapi.go", "server.go"} {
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

func documentedRoutes(t *testing.T) map[string]bool {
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

func TestOpenAPIContract_MatchesRegisteredRoutes(t *testing.T) {
	registered := registeredRoutes(t)
	documented := documentedRoutes(t)

	var drift []string
	for key := range documented {
		if _, ok := registered[key]; !ok {
			drift = append(drift, "documented but not registered: "+key)
		}
	}
	for key := range registered {
		if documented[key] {
			continue
		}
		if _, ok := undocumentedRoutes[key]; ok {
			continue
		}
		// The admin API is session-authenticated, a different audience, and
		// documented in docs/api/admin.md; openapi.json is the client API.
		if strings.HasPrefix(strings.SplitN(key, " ", 2)[1], "/api/admin/") {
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
