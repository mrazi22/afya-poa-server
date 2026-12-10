// Package fake holds in-memory versions of Identity's ports, for the tests of the use cases and of
// other modules' wiring.
package fake

import (
	"context"
	"encoding/hex"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
)

// RateStore is an in-memory ports.RateStore. It uses the same arithmetic (domain.Read) as the
// Postgres store, so what a test sees here is what production does.
type RateStore struct {
	mu     sync.Mutex
	events map[string][]time.Time
	// Keys records every hashed key the store was asked about, so a test can check that no raw
	// phone number or address ever reached it.
	Keys [][]byte
}

var _ ports.RateStore = (*RateStore)(nil)

// NewRateStore returns an empty store.
func NewRateStore() *RateStore { return &RateStore{events: map[string][]time.Time{}} }

func id(b ports.HashedBucket) string { return string(b.Scope) + "/" + hex.EncodeToString(b.Key) }

// Take implements ports.RateStore.
func (s *RateStore) Take(_ context.Context, now time.Time, buckets []ports.HashedBucket) (ports.RateOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := ports.RateOutcome{Allowed: true, Readings: make([][]domain.Reading, len(buckets))}
	for i, b := range buckets {
		s.Keys = append(s.Keys, b.Key)
		out.Readings[i] = domain.Read(now, s.events[id(b)], b.Limits)
		for _, r := range out.Readings[i] {
			if r.Exceeded() {
				out.Allowed = false
			}
		}
	}
	if out.Allowed {
		for _, b := range buckets {
			s.events[id(b)] = append(s.events[id(b)], now)
		}
	}
	return out, nil
}

// Peek implements ports.RateStore.
func (s *RateStore) Peek(_ context.Context, now time.Time, buckets []ports.HashedBucket) ([][]domain.Reading, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]domain.Reading, len(buckets))
	for i, b := range buckets {
		out[i] = domain.Read(now, s.events[id(b)], b.Limits)
	}
	return out, nil
}

// Prune implements ports.RateStore.
func (s *RateStore) Prune(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, ts := range s.events {
		kept := ts[:0]
		for _, t := range ts {
			if t.Before(before) {
				n++
			} else {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(s.events, k)
		} else {
			s.events[k] = kept
		}
	}
	return n, nil
}
