package auth

// Client-key hashing on the request path.
//
// Spec: a 256-bit client secret does not need Argon2id's brute-force resistance
// (storage/keyhash.go). The only scheme that hashes and verifies is the
// master-key-keyed MAC; the earlier Argon2id procedure is refused at the
// write boundary and verifies through no path. What must not happen: the raw
// secret reaching the database.

import (
	"context"
	"strings"
	"testing"

	"github.com/tubeof/proxyllm/internal/config"
	"github.com/tubeof/proxyllm/internal/pgtest"
	"github.com/tubeof/proxyllm/internal/storage"
)

func TestCreateClientKey_UsesTheKeyedMacWhenTheStoreHasAMasterKey(t *testing.T) {
	st := newTestStore(t)
	st.SetKeyHasher(storage.NewKeyHasher([]byte("master-key-material-for-tests")))

	id, key, err := CreateClientKey(context.Background(), st, "hmac-key")
	if err != nil {
		t.Fatalf("CreateClientKey: %v", err)
	}
	prefix, secret, ok := splitClientKey(key)
	if !ok {
		t.Fatalf("generated key does not parse: %q", key)
	}

	rows, err := st.ListClientKeysByPrefix(context.Background(), prefix)
	if err != nil {
		t.Fatalf("ListClientKeysByPrefix: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("rows = %+v, want the key just created", rows)
	}
	if !strings.HasPrefix(rows[0].KeyHash, "$hmacsha256$v=1$") {
		t.Errorf("stored hash = %q, want the keyed-MAC scheme", rows[0].KeyHash)
	}
	// The one thing that must never happen: the secret itself in the row.
	if strings.Contains(rows[0].KeyHash, secret) {
		t.Error("the stored row contains the raw secret")
	}
}

// The write boundary refuses a hash of the earlier procedure: a store with
// no master-key-derived hasher cannot create client keys at all, so no row
// of the earlier form can ever enter the table.
func TestCreateClientKey_RefusedWithoutAMasterKeyDerivedHasher(t *testing.T) {
	st, err := storage.Open(config.StorageConfig{URL: pgtest.URL(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, _, err := CreateClientKey(context.Background(), st, "no-hasher"); err == nil {
		t.Fatal("CreateClientKey without a master-key-derived hasher must be refused")
	}
}
