// Package ports holds the interfaces Identity's use cases need from the outside world. Real
// adapters live in internal/adapters/<name>; each has an in-memory fake in internal/adapters/fake.
package ports

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

// Hasher makes keyed hashes. The platform's *crypto.KeyedHasher is one. It returns nil for an
// empty purpose.
type Hasher interface {
	Hash(purpose, data string) []byte
}

// A HashedBucket is one thing being counted, with its key already hashed: the store never sees a
// phone number or an address.
type HashedBucket struct {
	Scope  domain.Scope
	Key    []byte
	Limits []domain.Limit
}

// RateOutcome is what a store found. Readings has one slice per bucket, in the order the buckets
// were given, with one reading per limit: what each limit said before this attempt was recorded.
type RateOutcome struct {
	Allowed  bool
	Readings [][]domain.Reading
}

// RateStore counts allowed attempts per key.
type RateStore interface {
	// Take reads every bucket and, only if no limit on any of them is exceeded, records one attempt
	// on each, all in one atomic step: two requests racing for the last place cannot both get it,
	// and an attempt refused on one key uses up nothing on the others. It runs on its own
	// connection and transaction, so the record outlives a request that is rolled back.
	Take(ctx context.Context, now time.Time, buckets []HashedBucket) (RateOutcome, error)

	// Peek reads what Take would read, without recording anything and without taking locks: one
	// slice of readings per bucket, one reading per limit. It is for deciding how careful to be (is a
	// proof of work needed?); only Take decides whether an attempt is allowed.
	Peek(ctx context.Context, now time.Time, buckets []HashedBucket) ([][]domain.Reading, error)

	// Prune deletes attempts stamped before the given time and returns how many.
	Prune(ctx context.Context, before time.Time) (int64, error)
}
