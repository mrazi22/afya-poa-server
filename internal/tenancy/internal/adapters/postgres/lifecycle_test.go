package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var noLifeEntry = func(context.Context, db.DBTX) error { return nil }

func (s billSide) life(t *testing.T) ports.LifecycleStore {
	t.Helper()
	l, ok := s.bill.(ports.LifecycleStore)
	if !ok {
		t.Fatal("the store does not suspend")
	}
	return l
}

func TestSuspendingAndReinstatingMoveTheClinicItsHistoryAndItsEventTogether(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		life := s.life(t)
		c := s.newClinic(t, "lifecycle", domain.Real)
		s.setStatus(c.ID, domain.Active, "")

		var entries int
		got, err := life.Suspend(ctx, c.ID, domain.Cause, "a patient complained", "platform:op", bT0, func(context.Context, db.DBTX) error { entries++; return nil })
		if err != nil || got.From != domain.Active || got.To != domain.Suspended || got.Reason != domain.Cause || got.Mode != domain.ReadOnly || entries != 1 {
			t.Fatalf("Suspend: %+v, %v, entries %d", got, err, entries)
		}
		if st, why := s.status(c.ID); st != domain.Suspended || why != domain.Cause {
			t.Errorf("status %s for %s", st, why)
		}
		var suspended []billingEvent
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventSuspended {
				suspended = append(suspended, e)
			}
		}
		if len(suspended) != 1 || suspended[0].Payload["reason"] != "CAUSE" || suspended[0].Payload["mode"] != "READ_ONLY" || suspended[0].Payload["to"] != "SUSPENDED" {
			t.Errorf("the event: %+v", suspended)
		}
		if s.pg != nil {
			var note, reason, actor string
			var at *time.Time
			if err := s.pg.owner.QueryRow(ctx, `SELECT note, reason, actor FROM tenancy.status_history WHERE clinic_id = $1 ORDER BY id DESC LIMIT 1`, c.ID).Scan(&note, &reason, &actor); err != nil {
				t.Fatal(err)
			}
			if note != "a patient complained" || reason != "CAUSE" || actor != "platform:op" {
				t.Errorf("history: %q %q %q", note, reason, actor)
			}
			if err := s.pg.owner.QueryRow(ctx, `SELECT suspended_at FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).Scan(&at); err != nil || at == nil || !at.Equal(bT0) {
				t.Errorf("suspended_at %v, %v", at, err)
			}
		}

		// Not twice, and not from where the action does not apply.
		if _, err := life.Suspend(ctx, c.ID, domain.Incident, "again", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("suspending a suspended clinic: %v", err)
		}
		if _, err := life.Suspend(ctx, ids.New(), domain.Cause, "x", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}

		back, err := life.Reinstate(ctx, c.ID, "cleared", "platform:op", bT0.Add(time.Hour), noLifeEntry)
		if err != nil || back.To != domain.Active || back.Mode != domain.Normal {
			t.Fatalf("Reinstate: %+v, %v", back, err)
		}
		if st, why := s.status(c.ID); st != domain.Active || why != "" {
			t.Errorf("status %s for %q after reinstating", st, why)
		}
		if s.pg != nil {
			var at *time.Time
			if err := s.pg.owner.QueryRow(ctx, `SELECT suspended_at FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).Scan(&at); err != nil || at != nil {
				t.Errorf("suspended_at %v after reinstating, %v", at, err)
			}
		}
		if _, err := life.Reinstate(ctx, c.ID, "again", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("reinstating an active clinic: %v", err)
		}
		if _, err := life.Reinstate(ctx, ids.New(), "x", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
	})
}

func TestAFailingEntryUndoesTheSuspensionAndTheStatesThatCannotBeSuspendedAreRefused(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		life := s.life(t)
		c := s.newClinic(t, "atomic-life", domain.Real)
		s.setStatus(c.ID, domain.Active, "")
		boom := errors.New("audit is down")
		if _, err := life.Suspend(ctx, c.ID, domain.Cause, "x", "platform:op", bT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if st, _ := s.status(c.ID); st != domain.Active {
			t.Errorf("the clinic moved without its entry: %s", st)
		}
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventSuspended {
				t.Error("an event was left behind")
			}
		}

		// Demo clinics, clinics in setup and archived ones are not suspended; non-payment can be made stricter.
		demo := s.newClinic(t, "demo-life", domain.Demo)
		s.setStatus(demo.ID, domain.Active, "")
		setup := s.newClinic(t, "setup-life", domain.Real)
		gone := s.newClinic(t, "gone-life", domain.Real)
		s.setStatus(gone.ID, domain.Archived, "")
		for name, id := range map[string]ids.ID{"demo": demo.ID, "setup": setup.ID, "archived": gone.ID} {
			if _, err := life.Suspend(ctx, id, domain.Cause, "x", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrCannotChange) {
				t.Errorf("%s: %v", name, err)
			}
		}
		late := s.newClinic(t, "late-life", domain.Real)
		s.setStatus(late.ID, domain.Suspended, domain.Nonpayment)
		if _, err := life.Reinstate(ctx, late.ID, "mistake", "platform:op", bT0, noLifeEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("reinstating a non-payment suspension by hand: %v", err)
		}
		if got, err := life.Suspend(ctx, late.ID, domain.Incident, "breach", "platform:op", bT0, noLifeEntry); err != nil || got.Mode != domain.ReadOnly {
			t.Errorf("making a non-payment suspension stricter: %+v, %v", got, err)
		}
	})
}

func TestTwoOperatorsSuspendingAtOnceSuspendOnce(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		if s.pg == nil {
			t.Skip("needs the database's row lock")
		}
		ctx := context.Background()
		life := s.life(t)
		c := s.newClinic(t, "race-life", domain.Real)
		s.setStatus(c.ID, domain.Active, "")
		var wg sync.WaitGroup
		results := make([]error, 6)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i] = life.Suspend(ctx, c.ID, domain.Cause, "race", "platform:op", bT0, noLifeEntry)
			}()
		}
		wg.Wait()
		ok, refused := 0, 0
		for _, err := range results {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ports.ErrCannotChange):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}
		if ok != 1 || refused != 5 {
			t.Errorf("%d suspended, %d refused", ok, refused)
		}
		n := 0
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventSuspended {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d events", n)
		}
	})
}
