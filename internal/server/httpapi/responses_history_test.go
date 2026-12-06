// The HTTP previous_response_id store is bounded PER CLIENT KEY, not per
// process: a global cap lets one key evict another key's ids, and 64
// full conversations is generous memory for a proxy holding answers in
// RAM. The contract: per key 16 entries, oldest evicted first (the
// documented "send the full input" 404 applies to that key's own old
// turns only); other keys and later turns stay addressable.
package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/tubeof/proxyllm/internal/auth"
)

func goldenResponseWithID(t *testing.T, id string) string {
	t.Helper()
	base := string(golden(t, "openai/responses-response.json"))
	var w map[string]any
	if err := json.Unmarshal([]byte(base), &w); err != nil {
		t.Fatal(err)
	}
	w["id"] = id
	raw, _ := json.Marshal(w)
	return string(raw)
}

func chainResponses(t *testing.T, e *env, key string, turns int) []string {
	t.Helper()
	ids := make([]string, 0, turns)
	for i := 0; i < turns; i++ {
		id := "resp_test_" + strconv.Itoa(i)
		e.mock.Enqueue(mockJSON(t, http.StatusOK, goldenResponseWithID(t, id)))
		body := `{"model":"gpt-5","input":"turn"}`
		if i > 0 {
			body = `{"model":"gpt-5","input":"turn","previous_response_id":"` + ids[i-1] + `"}`
		}
		status, respBody := postAs(t, e, key, body)
		if status != http.StatusOK {
			t.Fatalf("turn %d: status %d: %s", i, status, respBody)
		}
		ids = append(ids, id)
	}
	return ids
}

func postAs(t *testing.T, e *env, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/responses", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return e.do(t, req)
}

func TestResponsesHistory_PerKeyBoundEvictsOnlyOldestOwnTurns(t *testing.T) {
	e := newEnv(t)
	ids := chainResponses(t, e, e.key, 50)

	// The newest turn still chains.
	e.mock.Enqueue(mockJSON(t, http.StatusOK, goldenResponseWithID(t, "resp_test_followup")))
	status, body := postAs(t, e, e.key,
		`{"model":"gpt-5","input":"next","previous_response_id":"`+ids[49]+`"}`)
	if status != http.StatusOK {
		t.Fatalf("newest turn evicted: %d %s", status, body)
	}
	// A turn older than the per-key bound is the documented 404.
	status, _ = postAs(t, e, e.key,
		`{"model":"gpt-5","input":"old","previous_response_id":"`+ids[10]+`"}`)
	if status != http.StatusNotFound {
		t.Fatalf("turn 10 still remembered after %d turns: %d", len(ids), status)
	}

	// A second client key keeps its ids: per-key bounds, not per process.
	_, secondKey, err := auth.CreateClientKey(t.Context(), e.store, "second")
	if err != nil {
		t.Fatal(err)
	}
	chained := chainResponses(t, e, secondKey, 3)
	e.mock.Enqueue(mockJSON(t, http.StatusOK, goldenResponseWithID(t, "resp_test_second_followup")))
	status, body = postAs(t, e, secondKey,
		`{"model":"gpt-5","input":"next","previous_response_id":"`+chained[2]+`"}`)
	if status != http.StatusOK {
		t.Fatalf("second key's turn evicted by the first key's history: %d %s", status, body)
	}
}
