package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
)

// Errors for a limiter call that is wrong, as opposed to a limit that is reached.
var (
	ErrNoBuckets    = errors.New("identity: a rate-limit call needs at least one bucket")
	ErrBadBucket    = errors.New("identity: a rate-limit bucket needs a known scope, a key and sound limits")
	ErrDuplicateKey = errors.New("identity: the same scope and key appear twice in one rate-limit call")
)

// Trip is one limit that refused an attempt.
type Trip struct {
	Scope      domain.Scope
	Limit      domain.Limit
	RetryAfter time.Duration
}

// Usage is how much of one limit is used. After an allowed attempt it counts that attempt, so a
// caller can raise the alert when a clinic's daily budget passes 80 percent (design ID3).
type Usage struct {
	Scope domain.Scope
	Limit domain.Limit
	Used  int
}

// Verdict is the limiter's answer. When Allowed is false Trips says which limits refused it, and
// nothing was recorded on any key.
type Verdict struct {
	Allowed bool
	Trips   []Trip
	Usage   []Usage
}

// RetryAfter is how long until every limit that refused would allow another attempt: the longest
// wait among the trips. It is zero for an allowed attempt.
func (v Verdict) RetryAfter() time.Duration {
	var longest time.Duration
	for _, t := range v.Trips {
		longest = max(longest, t.RetryAfter)
	}
	return longest
}

// Limiter is the rate-limit helper: counters for codes per phone, address and clinic, wrong dates
// of birth per phone, and sign-in attempts per address (design section 6.4). Only allowed
// attempts are counted, so an attacker cannot extend their own lockout by hammering, and a refused
// attempt on one key never uses up another key's allowance.
type Limiter struct {
	Store   ports.RateStore
	Secrets Secrets
	Clock   clock.Clock
}

// hash checks the buckets and hashes their keys: the store sees no phone number and no address.
func (l *Limiter) hash(buckets []domain.Bucket) ([]ports.HashedBucket, error) {
	if len(buckets) == 0 {
		return nil, ErrNoBuckets
	}
	hashed := make([]ports.HashedBucket, len(buckets))
	seen := map[string]bool{}
	for i, b := range buckets {
		if !b.Scope.Valid() || b.Key == "" || len(b.Limits) == 0 {
			return nil, fmt.Errorf("%w (bucket %d)", ErrBadBucket, i)
		}
		for _, lim := range b.Limits {
			if err := lim.Validate(); err != nil {
				return nil, fmt.Errorf("bucket %d: %w", i, err)
			}
		}
		id := string(b.Scope) + "\x00" + b.Key
		if seen[id] {
			return nil, ErrDuplicateKey
		}
		seen[id] = true
		hashed[i] = ports.HashedBucket{Scope: b.Scope, Key: l.Secrets.RateKey(b.Scope, b.Key), Limits: b.Limits}
	}
	return hashed, nil
}

// Peek reads the buckets without recording an attempt: one slice of readings per bucket, one
// reading per limit. It is for deciding how careful to be, never for deciding whether to allow an
// attempt, because nothing is locked between a Peek and a Take.
func (l *Limiter) Peek(ctx context.Context, buckets ...domain.Bucket) ([][]domain.Reading, error) {
	hashed, err := l.hash(buckets)
	if err != nil {
		return nil, err
	}
	out, err := l.Store.Peek(ctx, l.Clock.Now(), hashed)
	if err != nil {
		return nil, fmt.Errorf("identity: rate limit: %w", err)
	}
	return out, nil
}

// Take asks for one attempt on every bucket at once. If every limit has room, one attempt is
// recorded on each bucket and the verdict is allowed. If any limit is full, nothing is recorded and
// the verdict names every limit that refused. The keys are hashed here: the store sees no phone
// number and no address.
func (l *Limiter) Take(ctx context.Context, buckets ...domain.Bucket) (Verdict, error) {
	hashed, err := l.hash(buckets)
	if err != nil {
		return Verdict{}, err
	}
	out, err := l.Store.Take(ctx, l.Clock.Now(), hashed)
	if err != nil {
		return Verdict{}, fmt.Errorf("identity: rate limit: %w", err)
	}

	v := Verdict{Allowed: out.Allowed}
	for i, b := range buckets {
		for j, lim := range b.Limits {
			r := out.Readings[i][j]
			if r.Exceeded() {
				v.Trips = append(v.Trips, Trip{Scope: b.Scope, Limit: lim, RetryAfter: r.RetryAfter})
			}
			used := r.Used
			if out.Allowed {
				used++
			}
			v.Usage = append(v.Usage, Usage{Scope: b.Scope, Limit: lim, Used: used})
		}
	}
	return v, nil
}
