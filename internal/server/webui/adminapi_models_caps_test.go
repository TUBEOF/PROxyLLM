// Model-row capabilities: the blob is an OBJECT or absent. `null` is not a
// shape the capability layer can read (it collapses capability learning's
// parse into a nil map) and carries no information an empty object does not,
// so the write rejects it — admin models CRUD contract (putModel).
package webui

import (
	"net/http"
	"testing"
)

func TestModels_PutModelRejectsNullCapabilities(t *testing.T) {
	env := newAdminEnv(t)
	s := env.bootstrap(t, "operator")
	w := env.authedCall(t, http.MethodPut, "/api/admin/providers/prov-a",
		`{"type":"ollama-cloud","name":"My endpoint","config":{}}`, s)
	assertStatus(t, w, http.StatusOK, "put provider")

	w = env.authedCall(t, http.MethodPut, "/api/admin/models/m1",
		`{"provider_id":"prov-a","name":"m1","capabilities":null,"priority":0}`, s)
	assertStatus(t, w, http.StatusBadRequest, "put model with null capabilities")

	w = env.authedCall(t, http.MethodPut, "/api/admin/models/m1",
		`{"provider_id":"prov-a","name":"m1","priority":0}`, s)
	assertStatus(t, w, http.StatusOK, "put model without a capabilities field (absent = {})")
}
