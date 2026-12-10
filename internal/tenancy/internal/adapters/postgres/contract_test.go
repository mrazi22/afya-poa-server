package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// The tests in this file are one set of expectations run twice: against the in-memory store the use
// case tests rely on and against the real database, as the API's role and as the console's role. If
// the two ever disagree, the use case tests are testing a store that does not exist.

// side is what one kind of store looks like to the contract tests.
type side struct {
	reader  ports.Reader
	console ports.Console
	events  func(clinic ids.ID) int // how many clinic.created events are waiting for it
	clean   func(clinics ...ids.ID)
}

func eachStore(t *testing.T, run func(t *testing.T, s side)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		f := fake.NewStore(time.Now)
		run(t, side{reader: f, console: f, clean: func(...ids.ID) {}, events: func(c ids.ID) int {
			n := 0
			for _, e := range f.Events() {
				if e.Payload.ClinicID == c {
					n++
				}
			}
			return n
		}})
	})
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		run(t, side{reader: e.reader(), console: e.consoleStore(t), clean: func(c ...ids.ID) { e.clean(t, c...) },
			events: func(c ids.ID) int {
				var n int
				if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1`, c).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}})
	})
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCreateStoresTheClinicAndItsSteps(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "store")
		s.clean(c.ID)
		created, err := s.console.Create(ctx, c, "platform:test")
		if err != nil || !created {
			t.Fatalf("Create = %v, %v", created, err)
		}

		got, ok, err := s.console.Find(ctx, c.ID)
		if err != nil || !ok {
			t.Fatalf("Find = %v, %v", ok, err)
		}
		want := c
		want.CreatedAt = got.CreatedAt // the database keeps microseconds
		if got != want {
			t.Errorf("Find = %+v\nwant   %+v", got, want)
		}
		if got.CreatedAt.Sub(c.CreatedAt).Abs() > time.Millisecond {
			t.Errorf("created at %v, want %v", got.CreatedAt, c.CreatedAt)
		}

		steps, err := s.console.Steps(ctx, c.ID)
		mustNil(t, err)
		if len(steps) != len(domain.Steps) {
			t.Fatalf("%d steps, want %d", len(steps), len(domain.Steps))
		}
		for i, st := range steps {
			wantStatus := domain.StepPending
			if domain.Steps[i] == domain.StepRegistry {
				wantStatus = domain.StepDone
			}
			if st.Step != domain.Steps[i] || st.Status != wantStatus {
				t.Errorf("step %d = %s %s, want %s %s", i, st.Step, st.Status, domain.Steps[i], wantStatus)
			}
		}
	})
}

func TestTheAPIReadsAClinicWithoutTheOwnersAddress(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "reads")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)

		got, ok, err := s.reader.Clinic(ctx, c.ID)
		if err != nil || !ok {
			t.Fatalf("Clinic = %v, %v", ok, err)
		}
		if got.OwnerEmail != "" || got.LegalName != c.LegalName || got.PublicPhone != "+254722000000" || got.Address != "Moi Avenue, Nairobi" || got.Status != domain.PendingSetup {
			t.Errorf("got %+v", got)
		}
		if _, ok, err := s.reader.Clinic(ctx, ids.New()); err != nil || ok {
			t.Errorf("an unknown clinic: %v, %v", ok, err)
		}
	})
}

func TestResolveFindsOneExactAddress(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "resolve")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)

		got, ok, err := s.reader.Resolve(ctx, c.Slug)
		want := ports.Resolved{ID: c.ID, Kind: domain.Real, Status: domain.PendingSetup, DisplayName: "Mercy Clinic", PublicPhone: "+254722000000"}
		if err != nil || !ok || got != want {
			t.Errorf("Resolve = %+v, %v, %v; want %+v", got, ok, err, want)
		}
		for _, other := range []domain.Slug{"resolve", domain.Slug(c.Slug + "x"), domain.Slug(c.Slug[:len(c.Slug)-1]), "no-such-clinic"} {
			if r, ok, err := s.reader.Resolve(ctx, other); err != nil || ok {
				t.Errorf("Resolve(%q) = %+v, %v, %v; want nothing", other, r, ok, err)
			}
		}
	})
}

func TestCreateIsRepeatableAndRefusesWhatClashes(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "again")
		s.clean(c.ID)
		created, err := s.console.Create(ctx, c, "platform:test")
		if err != nil || !created {
			t.Fatalf("first: %v, %v", created, err)
		}
		created, err = s.console.Create(ctx, c, "platform:test")
		if err != nil || created {
			t.Errorf("the same clinic again: %v, %v", created, err)
		}

		other := c
		other.DisplayName = "Another Name"
		if _, err := s.console.Create(ctx, other, "platform:test"); !errors.Is(err, ports.ErrIdempotencyMismatch) {
			t.Errorf("same id, other names: %v", err)
		}

		clash := clinic(t, "clash")
		clash.Slug = c.Slug
		s.clean(clash.ID)
		if _, err := s.console.Create(ctx, clash, "platform:test"); !errors.Is(err, domain.ErrSlugTaken) {
			t.Errorf("a taken address: %v", err)
		}
		if _, ok, _ := s.console.Find(ctx, clash.ID); ok {
			t.Error("the clinic with the taken address was stored")
		}

		reserved := clinic(t, "reserved")
		reserved.Slug = "console"
		s.clean(reserved.ID)
		if _, err := s.console.Create(ctx, reserved, "platform:test"); !errors.Is(err, domain.ErrSlugReserved) {
			t.Errorf("a reserved address: %v", err)
		}
		if _, ok, _ := s.console.Find(ctx, reserved.ID); ok {
			t.Error("the clinic with a reserved address was stored")
		}

		// One refused clinic must not leave a half-made one: no history, no steps.
		if steps, _ := s.console.Steps(ctx, clash.ID); len(steps) != 0 {
			t.Errorf("a refused clinic has %d steps", len(steps))
		}
	})
}

func TestTheSameClinicCreatedAtOnceIsMadeOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "race")
		s.clean(c.ID)
		var wg sync.WaitGroup
		results := make(chan bool, 12)
		errs := make(chan error, 12)
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				created, err := s.console.Create(ctx, c, "platform:test")
				results <- created
				errs <- err
			}()
		}
		wg.Wait()
		close(results)
		close(errs)
		made := 0
		for created := range results {
			if created {
				made++
			}
		}
		for err := range errs {
			if err != nil {
				t.Errorf("a repeated create failed: %v", err)
			}
		}
		if made != 1 {
			t.Errorf("%d calls made the clinic, want 1", made)
		}
		if steps, _ := s.console.Steps(ctx, c.ID); len(steps) != len(domain.Steps) {
			t.Errorf("%d steps after the race", len(steps))
		}
	})
}

func TestTwoClinicsCannotTakeOneAddressAtOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		var cs []domain.Clinic
		base := clinic(t, "shared")
		for range 8 {
			c := clinic(t, "shared")
			c.Slug = base.Slug
			s.clean(c.ID)
			cs = append(cs, c)
		}
		var wg sync.WaitGroup
		out := make(chan error, len(cs))
		for _, c := range cs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := s.console.Create(ctx, c, "platform:test")
				out <- err
			}()
		}
		wg.Wait()
		close(out)
		won, taken := 0, 0
		for err := range out {
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrSlugTaken):
				taken++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}
		if won != 1 || taken != len(cs)-1 {
			t.Errorf("%d won and %d were told it is taken, want 1 and %d", won, taken, len(cs)-1)
		}
	})
}

func TestStepsAreAddedFinishedAndFailed(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "steps")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)

		// EnsureSteps adds what is missing and leaves what is there.
		mustNil(t, s.console.EnsureSteps(ctx, c.ID, []domain.Step{"later_step", domain.StepRegistry}))
		steps, _ := s.console.Steps(ctx, c.ID)
		if len(steps) != len(domain.Steps)+1 || steps[len(steps)-1].Step != "later_step" || steps[len(steps)-1].Status != domain.StepPending {
			t.Errorf("steps = %+v", steps)
		}
		if steps[0].Step != domain.StepRegistry || steps[0].Status != domain.StepDone {
			t.Errorf("EnsureSteps changed a step that was done: %+v", steps[0])
		}

		mustNil(t, s.console.Fail(ctx, c.ID, domain.StepKey, "the secrets store is down"))
		mustNil(t, s.console.Fail(ctx, c.ID, domain.StepKey, "still down"))
		st := stepOf(t, s, c.ID, domain.StepKey)
		if st.Status != domain.StepFailed || st.Attempts != 2 || st.LastError != "still down" {
			t.Errorf("after two failures: %+v", st)
		}

		mustNil(t, s.console.FinishKey(ctx, c.ID, 1))
		st = stepOf(t, s, c.ID, domain.StepKey)
		if st.Status != domain.StepDone || st.Attempts != 3 || st.LastError != "" {
			t.Errorf("after finishing: %+v", st)
		}
		// A late failure does not undo a finished step.
		mustNil(t, s.console.Fail(ctx, c.ID, domain.StepKey, "a straggler"))
		if st = stepOf(t, s, c.ID, domain.StepKey); st.Status != domain.StepDone || st.LastError != "" {
			t.Errorf("a failure undid a finished step: %+v", st)
		}
	})
}

func stepOf(t *testing.T, s side, clinic ids.ID, step domain.Step) domain.StepState {
	t.Helper()
	steps, err := s.console.Steps(context.Background(), clinic)
	mustNil(t, err)
	for _, st := range steps {
		if st.Step == step {
			return st
		}
	}
	t.Fatalf("no step %s", step)
	return domain.StepState{}
}

func TestFinishingTheKeyStepRecordsTheKey(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "key")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)
		if keys, err := s.reader.Keys(ctx, c.ID); err != nil || len(keys) != 0 {
			t.Fatalf("keys before: %v, %v", keys, err)
		}
		mustNil(t, s.console.FinishKey(ctx, c.ID, 1))
		mustNil(t, s.console.FinishKey(ctx, c.ID, 1)) // repeating it is harmless
		keys, err := s.reader.Keys(ctx, c.ID)
		if err != nil || len(keys) != 1 || keys[0] != (ports.KeyRecord{Version: 1, Status: "ACTIVE"}) {
			t.Errorf("keys = %+v, %v", keys, err)
		}
		other := ids.New()
		if keys, _ := s.reader.Keys(ctx, other); len(keys) != 0 {
			t.Errorf("another clinic has keys: %v", keys)
		}
	})
}

func TestFinishingTheIdentityStepClearsTheOwnersAddress(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "owner")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)
		if got, _, _ := s.console.Find(ctx, c.ID); got.OwnerEmail != "owner@mercy.example" {
			t.Fatalf("owner before = %q", got.OwnerEmail)
		}
		mustNil(t, s.console.FinishIdentity(ctx, c.ID))
		if got, _, _ := s.console.Find(ctx, c.ID); got.OwnerEmail != "" {
			t.Errorf("owner after = %q", got.OwnerEmail)
		}
		if st := stepOf(t, s, c.ID, domain.StepIdentity); st.Status != domain.StepDone {
			t.Errorf("step = %+v", st)
		}
	})
}

func TestTheAnnouncementIsRaisedOnceHoweverOftenAndHoweverMany(t *testing.T) {
	eachStore(t, func(t *testing.T, s side) {
		ctx := context.Background()
		c := clinic(t, "announce")
		s.clean(c.ID)
		_, err := s.console.Create(ctx, c, "platform:test")
		mustNil(t, err)
		ev := domain.ClinicCreated{ClinicID: c.ID, Slug: c.Slug.String(), Kind: c.Kind, Country: "KE", Timezone: "Africa/Nairobi"}

		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- s.console.FinishAnnounce(ctx, c.ID, ev)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("FinishAnnounce: %v", err)
			}
		}
		mustNil(t, s.console.FinishAnnounce(ctx, c.ID, ev))
		if n := s.events(c.ID); n != 1 {
			t.Errorf("%d events raised, want 1", n)
		}
		if st := stepOf(t, s, c.ID, domain.StepAnnounce); st.Status != domain.StepDone {
			t.Errorf("step = %+v", st)
		}
	})
}
