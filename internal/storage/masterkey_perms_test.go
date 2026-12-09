// An EXISTING master-key file with group/other bits set is a credential
// world-readable on the host — startup refuses it with a nameable error
// instead of silently sealing every stored secret behind a readable key.
package storage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadMasterKey_RefusesWorldReadableKeyfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "master.key")
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(path, []byte(key), 0o644); err != nil { //nolint:gosec // the LOOSE perms are the fixture
		t.Fatal(err)
	}
	_, _, err := LoadMasterKey("", false, path)
	if err == nil {
		t.Fatal("a 0644 keyfile was accepted")
	}
	if !strings.Contains(err.Error(), "master key") || !strings.Contains(err.Error(), "permission") {
		t.Errorf("error = %v, want a permissions refusal naming the key file", err)
	}
	// The strict bits clear it.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadMasterKey("", false, path); err != nil {
		t.Fatalf("0644 -> 0600 still refused: %v", err)
	}
}
