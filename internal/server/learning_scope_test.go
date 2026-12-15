// Learning is a VISION fact: a capability gap on a request that carried no
// image must not write vision=false into the model row (a sighted model
// rejecting a malformed non-image request stays sighted).
package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/routing"
	"github.com/tubeof/proxyllm/internal/storage"
)

func TestLearnCapabilityGap_NoImageRequestWritesNothing(t *testing.T) {
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := t.Context()
	if err := st.EnsureProvider(ctx, "prov-x", "custom-openai", "X"); err != nil {
		t.Fatal(err)
	}
	if err := st.PutModel(ctx, storage.Model{ID: "mx", ProviderID: "prov-x", Name: "mx",
		Capabilities: []byte(`{"vision":true}`)}); err != nil {
		t.Fatal(err)
	}
	s := &Server{store: st, logger: testLogger(t)}

	s.learnCapabilityGap(routing.ChainEntry{ProviderID: "prov-x", Model: "mx"}, 0)
	// The write is asynchronous for the 1-slot path; a no-image call must
	// return BEFORE any goroutine work (the guard is inline).
	poll := 0
	for ; poll < 20; poll++ {
		row, err := st.GetModel(ctx, "mx")
		if err != nil {
			t.Fatal(err)
		}
		var caps map[string]any
		if err := json.Unmarshal(row.Capabilities, &caps); err != nil {
			t.Fatalf("capabilities blob: %v", err)
		}
		if len(caps) != 1 || caps["vision"] != true {
			t.Fatalf("no-image learning wrote %s", row.Capabilities)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
