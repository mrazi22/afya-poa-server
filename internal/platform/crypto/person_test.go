package crypto_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func pkey(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestAPersonsValueOpensAndNothingElseOpensIt(t *testing.T) {
	ctx := context.Background()
	keys, err := crypto.NewStaticKeys(1, map[int][]byte{1: pkey(1)})
	if err != nil {
		t.Fatal(err)
	}
	p := crypto.PersonSealer{Keys: keys}
	sealed, err := p.Seal(ctx, []byte("dr@mercy.example"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("mercy")) {
		t.Error("the address is readable in the sealed value")
	}
	got, err := p.Open(ctx, sealed)
	if err != nil || string(got) != "dr@mercy.example" {
		t.Errorf("Open = %q, %v", got, err)
	}
	// A clinic's value is not the platform's, and the platform's is not a clinic's.
	clinic := ids.New()
	if _, err := (crypto.Sealer{Keys: keys}).Open(ctx, clinic, sealed); !errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("a person's value opened as a clinic's: %v", err)
	}
	forClinic, _ := (crypto.Sealer{Keys: keys}).Seal(ctx, clinic, []byte("x"))
	if _, err := p.Open(ctx, forClinic); !errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("a clinic's value opened as a person's: %v", err)
	}
	other, _ := crypto.NewStaticKeys(1, map[int][]byte{1: pkey(2)})
	if _, err := (crypto.PersonSealer{Keys: other}).Open(ctx, sealed); !errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("opened with another key: %v", err)
	}
}

func TestARotatedPlatformKeyStillOpensOldValues(t *testing.T) {
	ctx := context.Background()
	v1, _ := crypto.NewStaticKeys(1, map[int][]byte{1: pkey(1)})
	old, _ := (crypto.PersonSealer{Keys: v1}).Seal(ctx, []byte("old"))
	v2, err := crypto.NewStaticKeys(2, map[int][]byte{1: pkey(1), 2: pkey(2)})
	if err != nil {
		t.Fatal(err)
	}
	p := crypto.PersonSealer{Keys: v2}
	if got, err := p.Open(ctx, old); err != nil || string(got) != "old" {
		t.Errorf("an old value after rotation: %q, %v", got, err)
	}
	fresh, _ := p.Seal(ctx, []byte("new"))
	if _, err := (crypto.PersonSealer{Keys: v1}).Open(ctx, fresh); err == nil {
		t.Error("a value of version 2 opened without that key")
	}
}

func TestStaticKeysRefuseWhatCouldNotWork(t *testing.T) {
	for name, c := range map[string]struct {
		cur  int
		keys map[int][]byte
	}{
		"no current key":     {2, map[int][]byte{1: pkey(1)}},
		"version zero":       {0, map[int][]byte{0: pkey(1)}},
		"a short key":        {1, map[int][]byte{1: []byte("short")}},
		"a nil key":          {1, map[int][]byte{1: nil}},
		"a negative version": {1, map[int][]byte{1: pkey(1), -1: pkey(2)}},
	} {
		if _, err := crypto.NewStaticKeys(c.cur, c.keys); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The source keeps its own copy.
	raw := pkey(1)
	keys, _ := crypto.NewStaticKeys(1, map[int][]byte{1: raw})
	raw[0] = 9
	_, k, _ := keys.Current(context.Background(), ids.ID{})
	if k[0] != 1 {
		t.Error("changing the caller's slice changed the key")
	}
}
