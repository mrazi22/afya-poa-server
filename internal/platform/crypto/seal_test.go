package crypto_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// keys is a KeySource with versions that tests can add.
type keys struct {
	mu      sync.Mutex
	current map[ids.ID]int
	all     map[ids.ID]map[int][]byte
	err     error
}

func newKeys() *keys {
	return &keys{current: map[ids.ID]int{}, all: map[ids.ID]map[int][]byte{}}
}

func (k *keys) add(clinic ids.ID, version int, makeCurrent bool) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := make([]byte, 32)
	if _, err := crand.Read(key); err != nil {
		panic(err)
	}
	if k.all[clinic] == nil {
		k.all[clinic] = map[int][]byte{}
	}
	k.all[clinic][version] = key
	if makeCurrent {
		k.current[clinic] = version
	}
	return key
}

func (k *keys) Current(_ context.Context, clinic ids.ID) (int, []byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return 0, nil, k.err
	}
	v, ok := k.current[clinic]
	if !ok {
		return 0, nil, errors.New("no key")
	}
	return v, k.all[clinic][v], nil
}

func (k *keys) Version(_ context.Context, clinic ids.ID, version int) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return nil, k.err
	}
	key, ok := k.all[clinic][version]
	if !ok {
		return nil, errors.New("no such version")
	}
	return key, nil
}

func TestASealedValueOpensForItsClinicOnly(t *testing.T) {
	ctx := context.Background()
	ks, a, b := newKeys(), ids.New(), ids.New()
	ks.add(a, 1, true)
	ks.add(b, 1, true)
	s := crypto.Sealer{Keys: ks}

	sealed, err := s.Seal(ctx, a, []byte("+254722000000"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("254722")) {
		t.Error("the plain text is visible in the sealed value")
	}
	got, err := s.Open(ctx, a, sealed)
	if err != nil || string(got) != "+254722000000" {
		t.Errorf("Open = %q, %v", got, err)
	}
	if _, err := s.Open(ctx, b, sealed); !errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("another clinic opened it: %v", err)
	}
}

func TestTheClinicIsBoundIntoTheValueEvenWhenTwoClinicsShareAKey(t *testing.T) {
	ctx := context.Background()
	ks, a, b := newKeys(), ids.New(), ids.New()
	shared := ks.add(a, 1, true)
	ks.all[b] = map[int][]byte{1: shared}
	ks.current[b] = 1
	s := crypto.Sealer{Keys: ks}
	sealed, _ := s.Seal(ctx, a, []byte("secret"))
	if _, err := s.Open(ctx, b, sealed); !errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("a value moved to another clinic's row opened: %v", err)
	}
}

func TestEverySealIsDifferentAndEveryBitMatters(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}

	one, _ := s.Seal(ctx, a, []byte("same"))
	two, _ := s.Seal(ctx, a, []byte("same"))
	if bytes.Equal(one, two) {
		t.Fatal("two seals of one value are identical: the nonce is reused")
	}
	for i := range one {
		damaged := bytes.Clone(one)
		damaged[i] ^= 0x01
		if _, err := s.Open(ctx, a, damaged); err == nil {
			t.Errorf("a flipped bit at byte %d still opened", i)
		}
	}
	for n := range len(one) {
		if _, err := s.Open(ctx, a, one[:n]); err == nil {
			t.Errorf("a value cut to %d bytes opened", n)
		}
	}
	if _, err := s.Open(ctx, a, append(bytes.Clone(one), 0)); err == nil {
		t.Error("a value with a byte added opened")
	}
}

func TestEmptyAndLargeValues(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}
	for _, plain := range [][]byte{{}, bytes.Repeat([]byte("x"), 1<<20)} {
		sealed, err := s.Seal(ctx, a, plain)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Open(ctx, a, sealed); err != nil || !bytes.Equal(got, plain) {
			t.Errorf("%d bytes: %v", len(plain), err)
		}
	}
}

func TestARotatedKeyStillOpensWhatItSealed(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}
	old, _ := s.Seal(ctx, a, []byte("sealed under one"))

	ks.add(a, 2, true) // version 2 becomes current
	fresh, _ := s.Seal(ctx, a, []byte("sealed under two"))
	if old[4] != 1 || fresh[4] != 2 {
		t.Errorf("versions in the headers: %d and %d, want 1 and 2", old[4], fresh[4])
	}
	for sealed, want := range map[string][]byte{string(old): []byte("sealed under one"), string(fresh): []byte("sealed under two")} {
		if got, err := s.Open(ctx, a, []byte(sealed)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("Open = %q, %v; want %q", got, err, want)
		}
	}

	// The version is authenticated: relabelling a version-1 value as version 2 does not open it.
	relabelled := bytes.Clone(old)
	relabelled[4] = 2
	if _, err := s.Open(ctx, a, relabelled); err == nil {
		t.Error("a value relabelled with another key version opened")
	}
}

func TestAnOutageIsNotMistakenForABadValue(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}
	sealed, _ := s.Seal(ctx, a, []byte("x"))

	ks.err = errors.New("the secrets store is down")
	if _, err := s.Seal(ctx, a, []byte("x")); err == nil || errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("Seal during an outage: %v", err)
	}
	if _, err := s.Open(ctx, a, sealed); err == nil || errors.Is(err, crypto.ErrCannotOpen) {
		t.Errorf("Open during an outage: %v; a caller must be able to tell it from a damaged value", err)
	}
}

func TestOnlyASoundValueFromThisFormatOpens(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}
	sealed, _ := s.Seal(ctx, a, []byte("x"))

	future := bytes.Clone(sealed)
	future[0] = 2
	zero := bytes.Clone(sealed)
	copy(zero[1:5], []byte{0, 0, 0, 0})
	for name, v := range map[string][]byte{"nil": nil, "empty": {}, "a future format": future, "version zero": zero, "random": bytes.Repeat([]byte{7}, 60)} {
		if _, err := s.Open(ctx, a, v); !errors.Is(err, crypto.ErrCannotOpen) && name != "random" {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := s.Open(ctx, a, v); err == nil {
			t.Errorf("%s opened", name)
		}
	}
}

func TestAKeyOfTheWrongSizeIsRefusedAndNeverPrinted(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.all[a] = map[int][]byte{1: []byte("0123456789abcdef")} // 16 bytes
	ks.current[a] = 1
	_, err := crypto.Sealer{Keys: ks}.Seal(ctx, a, []byte("x"))
	if err == nil || strings.Contains(err.Error(), "0123456789") || strings.Contains(fmt.Sprint(err), "abcdef") {
		t.Errorf("err = %v", err)
	}
}

func TestSealingIsSafeFromManyGoroutines(t *testing.T) {
	ctx := context.Background()
	ks, a := newKeys(), ids.New()
	ks.add(a, 1, true)
	s := crypto.Sealer{Keys: ks}
	var wg sync.WaitGroup
	seen := sync.Map{}
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sealed, err := s.Seal(ctx, a, []byte(fmt.Sprint(i)))
			if err != nil {
				t.Error(err)
				return
			}
			if _, dup := seen.LoadOrStore(string(sealed[5:17]), true); dup {
				t.Error("a nonce was used twice")
			}
			if got, err := s.Open(ctx, a, sealed); err != nil || string(got) != fmt.Sprint(i) {
				t.Errorf("%d: %q %v", i, got, err)
			}
		}()
	}
	wg.Wait()
}
