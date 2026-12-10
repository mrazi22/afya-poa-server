// Package postgres is Identity's database adapter. The SQL is plain; the rules are in domain.
package postgres

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

// RateStore counts attempts in identity.rate_event with the API's connection pool.
type RateStore struct {
	Pool db.Beginner
}

var _ ports.RateStore = (*RateStore)(nil)

// Take implements ports.RateStore. It runs in a transaction of its own, so the attempt stays on
// record when the request that made it is rolled back.
//
// Each key is serialised by a transaction-scoped advisory lock taken in a fixed order (scope, then
// key), so two requests racing for the last place on a key queue up instead of both reading "one
// left", and two requests locking several keys cannot deadlock.
func (s *RateStore) Take(ctx context.Context, now time.Time, buckets []ports.HashedBucket) (ports.RateOutcome, error) {
	out := ports.RateOutcome{Allowed: true, Readings: make([][]domain.Reading, len(buckets))}
	err := db.InTx(ctx, s.Pool, func(tx pgx.Tx) error {
		order := make([]int, len(buckets))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int {
			if c := compareScope(buckets[a].Scope, buckets[b].Scope); c != 0 {
				return c
			}
			return bytes.Compare(buckets[a].Key, buckets[b].Key)
		})
		for _, i := range order {
			b := buckets[i]
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, string(b.Scope)+"/"+hex.EncodeToString(b.Key)); err != nil {
				return fmt.Errorf("lock %s: %w", b.Scope, err)
			}
		}

		out.Allowed = true
		for i, b := range buckets {
			var err error
			if out.Readings[i], err = readBucket(ctx, tx, now, b); err != nil {
				return err
			}
			for _, r := range out.Readings[i] {
				if r.Exceeded() {
					out.Allowed = false
				}
			}
		}
		if !out.Allowed {
			return nil
		}
		for _, b := range buckets {
			if _, err := tx.Exec(ctx, `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ($1, $2, $3)`,
				string(b.Scope), b.Key, now); err != nil {
				return fmt.Errorf("record %s: %w", b.Scope, err)
			}
		}
		return nil
	})
	if err != nil {
		return ports.RateOutcome{}, err
	}
	return out, nil
}

// readBucket reads the attempts on one key and applies its limits. Attempts stamped later than now
// count too (a clock that went backwards must not loosen a limit), so the lower bound is the only
// filter.
func readBucket(ctx context.Context, q db.DBTX, now time.Time, b ports.HashedBucket) ([]domain.Reading, error) {
	var longest time.Duration
	for _, l := range b.Limits {
		longest = max(longest, l.Window)
	}
	rows, err := q.Query(ctx, `SELECT at FROM identity.rate_event WHERE scope = $1 AND key_hash = $2 AND at > $3`,
		string(b.Scope), b.Key, now.Add(-longest))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.Scope, err)
	}
	events, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.Scope, err)
	}
	return domain.Read(now, events, b.Limits), nil
}

// Peek implements ports.RateStore. It takes no lock and writes nothing.
func (s *RateStore) Peek(ctx context.Context, now time.Time, buckets []ports.HashedBucket) ([][]domain.Reading, error) {
	out := make([][]domain.Reading, len(buckets))
	err := db.InTx(ctx, s.Pool, func(tx pgx.Tx) error {
		for i, b := range buckets {
			var err error
			if out[i], err = readBucket(ctx, tx, now, b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func compareScope(a, b domain.Scope) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Prune implements ports.RateStore.
func (s *RateStore) Prune(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := db.InTx(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM identity.rate_event WHERE at < $1`, before)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}
