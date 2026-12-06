// Capability learning on a model row whose stored capabilities blob is
// `null`: json.Unmarshal of null into a map leaves the map nil without an
// error, so the "unknown shapes degrade to a fresh object" guard bypasses —
// the merge must not panic (it runs on an unguarded goroutine in production).
package storage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
)

func TestMergeLearnedCapability_NullBlobDoesNotPanic(t *testing.T) {
	st, err := Open(config.StorageConfig{Path: filepath.Join(t.TempDir(), "x.db")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	if err := st.EnsureProvider(ctx, "p1", "custom-openai", "p1"); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	if err := st.PutModel(ctx, Model{ID: "m1", ProviderID: "p1", Name: "m1",
		Capabilities: json.RawMessage(`null`)}); err != nil {
		t.Fatalf("seed model: %v", err)
	}
	err = st.MergeLearnedCapability(ctx, "p1", "m1", "vision", false)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	row, err := st.GetModel(ctx, "m1")
	if err != nil {
		t.Fatalf("get model: %v", err)
	}
	if string(row.Capabilities) != `{"vision":false,"pinned":{}}` {
		t.Logf("capabilities after merge: %s", row.Capabilities)
	}
}
