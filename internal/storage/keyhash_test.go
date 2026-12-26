package storage

// Client-key hashing: a keyed MAC derived from the master key for
// 256-bit client secrets, Argon2id for admin passwords only.
//
// Spec: a 256-bit CSPRNG secret has nothing for a KDF to protect, and a
// keyed MAC verifies in microseconds. What must hold: guessing offline
// stays impossible from a stolen table alone, and a hash in the earlier
// Argon2id procedure verifies through NO path — the write side refuses
// it, and verification fail-closes on it.

import (
	"strings"
	"testing"
)

func TestKeyHasher_RoundTripAndRejects(t *testing.T) {
	const secret = "pk_abcdefgh_0mF3sQ7rT1uV9xY2zA4bC6dE8fG0hI2jK4lM6n" //nolint:gosec // a synthetic key for a hashing round trip, never a real credential
	h := NewKeyHasher([]byte("master-key-material-for-tests"))

	stored, err := h.Hash(secret)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if !strings.HasPrefix(stored, "$hmacsha256$v=1$") {
		t.Errorf("stored hash = %q, want the scheme prefix (verification dispatches on it)", stored)
	}
	if strings.Contains(stored, secret) {
		t.Error("the stored hash contains the secret")
	}
	if !h.Verify(stored, secret) {
		t.Error("Verify rejected the secret it just hashed")
	}
	if h.Verify(stored, "pk_abcdefgh_wrongwrongwrongwrongwrongwrongwro") {
		t.Error("Verify accepted a wrong secret")
	}
	// A different master key must not verify: the MAC is what binds the row to
	// this installation's key material.
	if NewKeyHasher([]byte("a different master key")).Verify(stored, secret) {
		t.Error("Verify accepted a hash built under another master key")
	}

	// Two hashes of the SAME secret differ (the salt), so a stolen table cannot
	// be compared against itself to spot duplicate keys.
	again, err := h.Hash(secret)
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if again == stored {
		t.Error("two hashes of one secret are identical — the salt is not applied")
	}
	if !h.Verify(again, secret) {
		t.Error("Verify rejected the second hash of the same secret")
	}

	// A tampered MAC fails closed.
	tampered := stored[:len(stored)-2] + "AA"
	if h.Verify(tampered, secret) {
		t.Error("Verify accepted a tampered MAC")
	}
	// Anything malformed fails closed.
	for _, bad := range []string{
		"",
		"secret",
		"$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA",
		"$hmacsha256$v=1$onlyonesegment",
		"$hmacsha256$v=2$c2FsdA$aGFzaA",
	} {
		if h.Verify(bad, secret) {
			t.Errorf("Verify accepted %q", bad)
		}
	}
}

func TestKeyHasher_KeyIDIsStableAndDistinct(t *testing.T) {
	a := NewKeyHasher([]byte("master-key-material-for-tests"))
	b := NewKeyHasher([]byte("master-key-material-for-tests"))
	c := NewKeyHasher([]byte("another masters key material"))

	if a.KeyID() != b.KeyID() {
		t.Error("KeyID is not stable for the same material")
	}
	if a.KeyID() == c.KeyID() {
		t.Error("KeyID collides across different material")
	}
	if strings.Contains(a.KeyID(), "master") {
		t.Error("KeyID leaks material")
	}
}

// The store's write/verify boundary: a keyed-MAC row under the
// master-key-derived hasher; a store with no hasher REFUSES the write; and
// a hash in the earlier Argon2id procedure verifies through NO path.
func TestStoreClientKeyHashing_MACOnlyAndEarlierFormRefused(t *testing.T) {
	s := openTokenStore(t)
	s.SetKeyHasher(NewKeyHasher([]byte("master-key-material-for-tests")))

	mac, err := s.HashClientKey("a-client-secret")
	if err != nil {
		t.Fatalf("HashClientKey: %v", err)
	}
	if !strings.HasPrefix(mac, "$hmacsha256$v=1$") {
		t.Fatalf("hash with a master key = %q, want the keyed-MAC scheme", mac)
	}
	if !s.VerifyClientKeyHash(mac, "a-client-secret") {
		t.Error("mac row rejected its own secret")
	}
	if s.VerifyClientKeyHash(mac, "wrong") {
		t.Error("mac row verified a wrong secret")
	}

	// A hash in the earlier Argon2id procedure is refused: nothing verifies
	// it, so no row of the earlier form can ever authenticate.
	earlier := "$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA"
	if s.VerifyClientKeyHash(earlier, "a-client-secret") {
		t.Error("the earlier Argon2id hash verified")
	}

	// An earlier-form write is refused at the boundary: a store with no
	// hasher cannot emit any hash, so no row of the earlier form can be
	// created (every client-key write goes through HashClientKey).
	bare, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = bare.Close() })
	if _, err := bare.HashClientKey("a-client-secret"); err == nil {
		t.Error("a store with no hasher must refuse the key-hash write")
	}
}

// A MAC row with no MAC key cannot be verified — fail closed, never open.
func TestStoreClientKeyHashing_MACRowWithoutKeyFailsClosed(t *testing.T) {
	s := openTokenStore(t)
	s.SetKeyHasher(NewKeyHasher([]byte("master-key-material-for-tests")))
	mac, err := s.HashClientKey("a-client-secret")
	if err != nil {
		t.Fatalf("HashClientKey: %v", err)
	}

	bare, err := Open(testCfg(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = bare.Close() })

	if bare.VerifyClientKeyHash(mac, "a-client-secret") {
		t.Error("a store without the MAC key verified a MAC row")
	}
}
