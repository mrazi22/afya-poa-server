package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
)

// scripted is a store whose transactions fail as they are told, so the retry rule is tested without a database.
type scripted struct {
	ports.Store
	results []error
	calls   int
}

func (s *scripted) InTx(_ context.Context, _ func(ports.Tx) error) error {
	i := s.calls
	s.calls++
	if i < len(s.results) {
		return s.results[i]
	}
	return nil
}

func pg(code string) error { return fmt.Errorf("commit: %w", &pgconn.PgError{Code: code}) }

func TestOnlyADeadlockASerialisationClashOrAStaleRowIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"a deadlock", pg("40P01"), true},
		{"a serialisation failure", pg("40001"), true},
		{"a stale row", fmt.Errorf("save: %w", ports.ErrStale), true},
		{"a unique violation", pg("23505"), false},
		{"a check violation", pg("23514"), false},
		{"a refusal of the code", ports.ErrCodeInUse, false},
		{"anything else", errors.New("boom"), false},
	} {
		if got := retryable(tc.err); got != tc.want {
			t.Errorf("%s: retryable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestATransactionIsTriedThreeTimesAtMostAndOnlyWhenItIsRetryable(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		results   []error
		wantCalls int
		wantErr   bool
	}{
		{"succeeds first time", nil, 1, false},
		{"succeeds after two deadlocks", []error{pg("40P01"), pg("40001")}, 3, false},
		{"gives up after three deadlocks", []error{pg("40P01"), pg("40P01"), pg("40P01"), pg("40P01")}, 3, true},
		{"does not retry a refusal", []error{ports.ErrCodeInUse}, 1, true},
		{"does not retry what it does not know", []error{errors.New("boom"), nil}, 1, true},
	} {
		st := &scripted{results: tc.results}
		s := &Service{Store: st}
		err := s.inTxWithRetry(ctx, func(ports.Tx) error { return nil })
		if st.calls != tc.wantCalls || (err != nil) != tc.wantErr {
			t.Errorf("%s: %d calls and error %v, want %d calls and error %v", tc.name, st.calls, err, tc.wantCalls, tc.wantErr)
		}
	}
}

func TestARetryGivesUpWhenTheCallerHas(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	st := &scripted{results: []error{pg("40P01"), pg("40P01"), pg("40P01")}}
	s := &Service{Store: st}
	cancel()
	if err := s.inTxWithRetry(ctx, func(ports.Tx) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if st.calls != 1 {
		t.Errorf("%d calls after the caller gave up", st.calls)
	}
}

func TestNobodyActingIsRefused(t *testing.T) {
	if _, err := actorOf(context.Background()); !errors.Is(err, ErrNoActor) {
		t.Errorf("nobody: %v", err)
	}
}
