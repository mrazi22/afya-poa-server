package crypto_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, crypto.MinKeyBytes) }

func TestKeyedHasher(t *testing.T) {
	h, err := crypto.NewKeyedHasher(key(1))
	if err != nil {
		t.Fatal(err)
	}

	a := h.Hash("audit.ip", "41.90.1.2")
	if len(a) != 32 {
		t.Fatalf("hash is %d bytes, want 32", len(a))
	}
	if !bytes.Equal(a, h.Hash("audit.ip", "41.90.1.2")) {
		t.Error("the same value and purpose gave different hashes, so patterns could not show")
	}
	if bytes.Equal(a, h.Hash("audit.ip", "41.90.1.3")) {
		t.Error("different values gave the same hash")
	}
	if bytes.Equal(a, h.Hash("ratelimit.ip", "41.90.1.2")) {
		t.Error("two purposes gave the same hash, so they could be matched against each other")
	}
	// The purpose and the data are separated: moving a character across the boundary changes the hash.
	if bytes.Equal(h.Hash("ab", "c"), h.Hash("a", "bc")) {
		t.Error("purpose and data ran together")
	}

	other, _ := crypto.NewKeyedHasher(key(2))
	if bytes.Equal(a, other.Hash("audit.ip", "41.90.1.2")) {
		t.Error("two keys gave the same hash")
	}
	if h.Hash("", "x") != nil {
		t.Error("an empty purpose should give no hash")
	}
}

func TestKeyedHasherRejectsAShortKey(t *testing.T) {
	_, err := crypto.NewKeyedHasher(make([]byte, crypto.MinKeyBytes-1))
	if err == nil || !strings.Contains(err.Error(), "at least") {
		t.Errorf("err = %v, want a refusal of the short key", err)
	}
}

func TestKeyedHasherKeepsItsOwnCopyOfTheKey(t *testing.T) {
	k := key(7)
	h, _ := crypto.NewKeyedHasher(k)
	before := h.Hash("p", "v")
	k[0] ^= 0xff // the caller reuses its buffer
	if !bytes.Equal(before, h.Hash("p", "v")) {
		t.Error("changing the caller's key slice changed the hasher")
	}
}
