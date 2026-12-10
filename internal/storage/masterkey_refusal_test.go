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
		// was generated. Root and filesystems without permission checks
		// ignore the 0500 mode, so the expectation follows what this
		// environment actually allows — the writable case asserts the
		// first-start outcome the same call then takes, nothing is skipped.
		dir := t.TempDir()
		unwritable := filepath.Join(dir, "ro")
		if err := os.Mkdir(unwritable, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unwritable, 0o700) }) //nolint:gosec // test temp dir, restored after the run
		probe := filepath.Join(unwritable, "probe")
		writable := os.WriteFile(probe, []byte("p"), 0o600) == nil
		_ = os.Remove(probe)
		key, generated, err := LoadMasterKey("", false, filepath.Join(unwritable, "master.key"))
		if !writable {
			if err == nil {
				t.Fatal("an unwritable key dir must fail the write")
			}
			if generated || key != nil {
				t.Errorf("failed generation reported generated=%v key=%v, want false/nil", generated, key != nil)
			}
			return
		}
		if err != nil {
			t.Fatalf("a writable key dir must produce the first-start key, got %v", err)
		}
		if len(key) != 32 || !generated {
			t.Fatalf("first start must hand out a generated 32-byte key, got %d bytes generated=%v", len(key), generated)
		}
	})

	t.Run("a key path through a file component refuses", func(t *testing.T) {
		// A regular file in place of a directory component makes the key
		// look-up fail with an error that is not "missing": the loader must
		// refuse without claiming a generation.
		dir := t.TempDir()
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		key, generated, err := LoadMasterKey("", false, filepath.Join(blocker, "master.key"))
		if runtime.GOOS == "windows" {
			// Windows reports the blocked look-up as a missing path, so the
			// loader generates normally there; the non-missing branch is the
			// POSIX shape. Still assert what this call actually does —
			// either an error or a generated key, never a bare success.
			if (err != nil && key == nil) || (err == nil && generated && len(key) == 32) {
				return
			}
			t.Fatalf("blocked key path: err %v, generated %v, key %d bytes", err, generated, len(key))
			return
		}
		if err == nil {
			t.Fatal("a key path through a file must refuse")
		}
		if generated || key != nil {
			t.Errorf("refusal reported generated=%v key=%v, want false/nil", generated, key != nil)
		}
	})
}
