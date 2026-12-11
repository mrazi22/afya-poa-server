// Package fake is an in-memory audit store for tests. It checks nothing the database checks (it has
// no transaction, no clinic isolation and no hash); it only remembers what the use case handed it.
package fake

import (
	"context"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

// Written is one entry the store was asked to write, and how.
type Written struct {
	Row        ports.Row
	Own        bool // written on its own connection (RecordDenied), not in the caller's transaction
	BestEffort bool // written under a savepoint, so a failure leaves the caller's transaction usable
	Platform   bool // written to the platform's own chain
}

// Store remembers every write. The zero value is ready to use.
type Store struct {
	mu     sync.Mutex
	writes []Written
	err    error
}

var _ ports.Store = (*Store)(nil)

// FailWith makes every later write return err, and not be remembered. Pass nil to stop failing.
func (s *Store) FailWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// Insert implements ports.Store. The transaction is ignored and may be nil.
func (s *Store) Insert(_ context.Context, _ db.DBTX, r ports.Row, bestEffort bool) error {
	return s.add(Written{Row: r, BestEffort: bestEffort})
}

// InsertOwn implements ports.Store.
func (s *Store) InsertOwn(_ context.Context, r ports.Row) error {
	return s.add(Written{Row: r, Own: true})
}

// InsertPlatform implements ports.Store.
func (s *Store) InsertPlatform(_ context.Context, _ db.DBTX, r ports.Row) error {
	return s.add(Written{Row: r, Platform: true})
}

func (s *Store) add(w Written) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.writes = append(s.writes, w)
	return nil
}

// Writes returns a copy of everything written so far, oldest first.
func (s *Store) Writes() []Written {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Written(nil), s.writes...)
}

// Rows returns just the rows, oldest first.
func (s *Store) Rows() []ports.Row {
	writes := s.Writes()
	rows := make([]ports.Row, len(writes))
	for i, w := range writes {
		rows[i] = w.Row
	}
	return rows
}
