package storage

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The generated flag must be TRUE exactly on the first-start path: a
// directory at the key path, an existing (loaded) key file, and any error
// path are not generations — a caller that creates credentials because the
// flag said so would mis-seal its state.
func TestLoadMasterKey_RefusalFlag(t *testing.T) {
	t.Run("directory at the key path refuses", func(t *testing.T) {
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "keydir")
		if err := os.Mkdir(keyPath, 0o700); err != nil {
			t.Fatal(err)
		}
		key, generated, err := LoadMasterKey("", false, keyPath)
		if err == nil {
			t.Fatalf("a directory at the key path must refuse, got a key (%d bytes)", len(key))
		}
		if generated {
			t.Error("a refusal must not report a generated key")
		}
		if key != nil {
			t.Error("a refusal must not hand out a key")
		}
	})

	t.Run("an existing key file loads without claiming generation", func(t *testing.T) {
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "master.key")
		// Pre-place a valid hex key with the right permissions (the loader
		// refuses loose ones).
		body := "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff\n"
		if runtime.GOOS != "windows" {
			if err := os.WriteFile(keyPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.WriteFile(keyPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		key, generated, err := LoadMasterKey("", false, keyPath)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(key) != 32 {
			t.Fatalf("key length = %d", len(key))
		}
		if generated {
			t.Error("a LOADED key must not report as generated — the caller would treat the file as its own creation")
		}
	})

	t.Run("generation errors still refuse", func(t *testing.T) {
		// An unwritable parent makes the persisted write fail after the key
		// was generated: refusal with no key, no generated flag.
		dir := t.TempDir()
		unwritable := filepath.Join(dir, "ro")
		if err := os.Mkdir(unwritable, 0o500); err != nil && runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission model required")
		}
		// 0500 for a test temp dir is safe (below the 64-bit uid range) —
		// the point is that the WRITE inside it fails, so the load path
		// refuses with no key and no generated flag.
		t.Cleanup(func() { _ = os.Chmod(unwritable, 0o700) }) //nolint:gosec // test temp dir, restored after the run
		key, generated, err := LoadMasterKey("", false, filepath.Join(unwritable, "master.key"))
		if err == nil {
			t.Fatal("an unwritable key dir must fail the write")
		}
		if generated || key != nil {
			t.Errorf("failed generation reported generated=%v key=%v, want false/nil", generated, key != nil)
		}
	})
}
