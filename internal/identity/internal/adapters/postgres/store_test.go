package postgres_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// The first group of tests is one set of expectations run twice, against the in-memory store the use
// case tests rely on and against the real database as the API's role. If the two ever disagree, the
// use case tests are testing a store that does not exist.

// eachStore runs run once for each kind of store, with two clinics that have no rows yet.
func eachStore(t *testing.T, run func(t *testing.T, s ports.Store, a, b ids.ID)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) { run(t, fake.NewStore(), ids.New(), ids.New()) })
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		a, b := ids.New(), ids.New()
		e.cleanClinics(t, a, b)
		run(t, &postgres.Store{Pool: e.app}, a, b)
	})
}

// cleanClinics removes the clinics' rows when the test ends. The owner connection is not held to
// row-level security, which is also how it can see them all.
func (e env) cleanClinics(t *testing.T, clinics ...ids.ID) {
	t.Helper()
	t.Cleanup(func() {
		for _, c := range clinics {
			for _, table := range []string{"identity.patient_session", "identity.otp_challenge", "identity.outbox"} {
				_, _ = e.owner.Exec(context.Background(), `DELETE FROM `+table+` WHERE clinic_id = $1`, c)
			}
		}
	})
}

func hash(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := crand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func challenge(t *testing.T, clinic ids.ID, phone []byte, at time.Time) domain.Challenge {
	t.Helper()
	return domain.NewChallenge(ids.NewAt(at), clinic, phone, hash(t), hash(t), "", at)
}

func session(t *testing.T, clinic ids.ID, at time.Time) domain.Session {
	t.Helper()
	return domain.NewSession(ids.New(), clinic, hash(t), hash(t), []byte("sealed"), hash(t), hash(t), ids.ID{}, at)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sameChallenge(t *testing.T, got, want domain.Challenge) {
	t.Helper()
	if got.ID != want.ID || got.Clinic != want.Clinic || !bytes.Equal(got.PhoneHash, want.PhoneHash) || !bytes.Equal(got.CodeHash, want.CodeHash) ||
		!bytes.Equal(got.IPHash, want.IPHash) || got.ReturnTo != want.ReturnTo || got.Attempts != want.Attempts || got.MaxAttempts != want.MaxAttempts ||
		!got.CreatedAt.Equal(want.CreatedAt) || !got.ExpiresAt.Equal(want.ExpiresAt) || !got.ConsumedAt.Equal(want.ConsumedAt) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func sameSession(t *testing.T, got, want domain.Session) {
	t.Helper()
	if got.ID != want.ID || got.Clinic != want.Clinic || !bytes.Equal(got.TokenHash, want.TokenHash) || got.State != want.State ||
		!bytes.Equal(got.PhoneHash, want.PhoneHash) || !bytes.Equal(got.PhoneEnc, want.PhoneEnc) || got.Patient != want.Patient || got.ViaLink != want.ViaLink ||
		!bytes.Equal(got.UAHash, want.UAHash) || !bytes.Equal(got.IPHash, want.IPHash) || !got.CreatedAt.Equal(want.CreatedAt) ||
		!got.LastSeenAt.Equal(want.LastSeenAt) || !got.ExpiresAt.Equal(want.ExpiresAt) || !got.EndedAt.Equal(want.EndedAt) || got.EndReason != want.EndReason {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestStoreCodesRoundTripAndTheNewestIsTheOneThatCounts(t *testing.T) {
	eachStore(t, func(t *testing.T, s ports.Store, a, b ids.ID) {
		ctx := t.Context()
		phone, other := hash(t), hash(t)
		first := challenge(t, a, phone, t0)
		second := challenge(t, a, phone, t0.Add(time.Minute))
		second.ReturnTo, second.IPHash = "/shifa/health-history?step=2", nil
		elsewhere := challenge(t, a, other, t0.Add(2*time.Minute))
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			for _, c := range []domain.Challenge{second, first, elsewhere} { // out of order on purpose
				if err := tx.InsertChallenge(ctx, c); err != nil {
					return err
				}
			}
			return nil
		}))

		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			got, ok, err := tx.LatestChallenge(ctx, phone)
			if err != nil || !ok {
				t.Fatalf("%v, %v", ok, err)
			}
			sameChallenge(t, got, second)
			if _, ok, _ := tx.LatestChallenge(ctx, hash(t)); ok {
				t.Error("a code for a phone that never asked")
			}
			return nil
		}))
		// The other clinic sees no codes at all.
		must(t, s.InTx(ctx, b, func(tx ports.Tx) error {
			if _, ok, _ := tx.LatestChallenge(ctx, phone); ok {
				t.Error("a code of another clinic was visible")
			}
			return nil
		}))

		// Trying it writes the tries and the time of use and nothing else.
		tried, _ := second.Try(t0.Add(2*time.Minute), true)
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error { return tx.SaveChallenge(ctx, tried) }))
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			got, _, _ := tx.LatestChallenge(ctx, phone)
			sameChallenge(t, got, tried)
			return nil
		}))
		// Saving a code that is not there, or that belongs to another clinic, is an error, not a no-op.
		if err := s.InTx(ctx, b, func(tx ports.Tx) error { return tx.SaveChallenge(ctx, tried) }); err == nil {
			t.Error("saved another clinic's code")
		}
	})
}

func TestStoreRollsBackWhatAFailedTransactionDid(t *testing.T) {
	eachStore(t, func(t *testing.T, s ports.Store, a, _ ids.ID) {
		ctx := t.Context()
		phone := hash(t)
		boom := errors.New("boom")
		err := s.InTx(ctx, a, func(tx ports.Tx) error {
			if err := tx.InsertChallenge(ctx, challenge(t, a, phone, t0)); err != nil {
				return err
			}
			if err := tx.InsertSession(ctx, session(t, a, t0)); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("got %v", err)
		}
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			if _, ok, _ := tx.LatestChallenge(ctx, phone); ok {
				t.Error("the code survived the rollback")
			}
			return nil
		}))
		if err := s.InTx(ctx, ids.ID{}, func(ports.Tx) error { return nil }); err == nil {
			t.Error("a transaction with no clinic ran")
		}
	})
}

func TestStoreRefusesRowsForAnotherClinicOrWithADuplicateKey(t *testing.T) {
	eachStore(t, func(t *testing.T, s ports.Store, a, b ids.ID) {
		ctx := t.Context()
		for name, write := range map[string]func(tx ports.Tx) error{
			"a code of another clinic":    func(tx ports.Tx) error { return tx.InsertChallenge(ctx, challenge(t, b, hash(t), t0)) },
			"a session of another clinic": func(tx ports.Tx) error { return tx.InsertSession(ctx, session(t, b, t0)) },
		} {
			if err := s.InTx(ctx, a, write); err == nil {
				t.Errorf("%s was written", name)
			}
		}
		sess := session(t, a, t0)
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error { return tx.InsertSession(ctx, sess) }))
		twin := session(t, a, t0)
		twin.TokenHash = sess.TokenHash // another session with the same cookie
		if err := s.InTx(ctx, a, func(tx ports.Tx) error { return tx.InsertSession(ctx, twin) }); err == nil {
			t.Error("two sessions share a cookie")
		}
		again := session(t, a, t0)
		again.ID = sess.ID
		if err := s.InTx(ctx, a, func(tx ports.Tx) error { return tx.InsertSession(ctx, again) }); err == nil {
			t.Error("two sessions share an id")
		}
	})
}

func TestStoreSessionsRoundTripAndEndOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s ports.Store, a, b ids.ID) {
		ctx := t.Context()
		link := ids.New()
		sess := session(t, a, t0)
		sess.ViaLink = link
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error { return tx.InsertSession(ctx, sess) }))

		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			byToken, ok, err := tx.SessionByToken(ctx, sess.TokenHash)
			if err != nil || !ok {
				t.Fatalf("%v, %v", ok, err)
			}
			sameSession(t, byToken, sess)
			byID, ok, _ := tx.SessionByID(ctx, sess.ID)
			if !ok {
				t.Fatal("not found by id")
			}
			sameSession(t, byID, sess)
			if _, ok, _ := tx.SessionByToken(ctx, hash(t)); ok {
				t.Error("a guessed cookie found a session")
			}
			return nil
		}))
		must(t, s.InTx(ctx, b, func(tx ports.Tx) error {
			if _, ok, _ := tx.SessionByToken(ctx, sess.TokenHash); ok {
				t.Error("another clinic found the session by its cookie")
			}
			if _, ok, _ := tx.SessionByID(ctx, sess.ID); ok {
				t.Error("another clinic found the session by its id")
			}
			// Nor can it touch, end or bind it.
			if err := tx.TouchSession(ctx, sess.ID, t0.Add(time.Minute)); err != nil {
				t.Error(err)
			}
			if ended, _ := tx.EndSession(ctx, sess.ID, t0.Add(time.Minute), domain.EndSignOut); ended {
				t.Error("another clinic ended the session")
			}
			if bound, _ := tx.BindSession(ctx, sess.ID, ids.New()); bound {
				t.Error("another clinic bound the session")
			}
			return nil
		}))

		// Activity moves forward, never back.
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			must(t, tx.TouchSession(ctx, sess.ID, t0.Add(5*time.Minute)))
			must(t, tx.TouchSession(ctx, sess.ID, t0.Add(2*time.Minute)))
			got, _, _ := tx.SessionByID(ctx, sess.ID)
			if !got.LastSeenAt.Equal(t0.Add(5 * time.Minute)) {
				t.Errorf("last seen %s", got.LastSeenAt.Sub(t0))
			}
			return nil
		}))

		// Ending happens once, with the first reason.
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			ended, err := tx.EndSession(ctx, sess.ID, t0.Add(6*time.Minute), domain.EndIdle)
			if err != nil || !ended {
				t.Fatalf("%v, %v", ended, err)
			}
			if again, _ := tx.EndSession(ctx, sess.ID, t0.Add(7*time.Minute), domain.EndSignOut); again {
				t.Error("an ended session was ended again")
			}
			must(t, tx.TouchSession(ctx, sess.ID, t0.Add(8*time.Minute))) // ignored
			if bound, _ := tx.BindSession(ctx, sess.ID, ids.New()); bound {
				t.Error("an ended session was bound")
			}
			got, _, _ := tx.SessionByID(ctx, sess.ID)
			if got.State != domain.Ended || got.EndReason != domain.EndIdle || !got.EndedAt.Equal(t0.Add(6*time.Minute)) || !got.LastSeenAt.Equal(t0.Add(5*time.Minute)) {
				t.Errorf("%+v", got)
			}
			return nil
		}))
	})
}

func TestStoreBindingAndEndingAPatientsSessions(t *testing.T) {
	eachStore(t, func(t *testing.T, s ports.Store, a, b ids.ID) {
		ctx := t.Context()
		patient, other := ids.New(), ids.New()
		var mine, mine2, theirs, elsewhere, unbound domain.Session
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			mine, mine2, theirs, unbound = session(t, a, t0), session(t, a, t0), session(t, a, t0), session(t, a, t0)
			for _, x := range []domain.Session{mine, mine2, theirs, unbound} {
				if err := tx.InsertSession(ctx, x); err != nil {
					return err
				}
			}
			for _, bind := range []struct {
				s domain.Session
				p ids.ID
			}{{mine, patient}, {mine2, patient}, {theirs, other}} {
				if ok, err := tx.BindSession(ctx, bind.s.ID, bind.p); err != nil || !ok {
					t.Fatalf("bind: %v, %v", ok, err)
				}
			}
			// Binding again to the same patient holds; to another does not.
			if ok, _ := tx.BindSession(ctx, mine.ID, patient); !ok {
				t.Error("binding twice to the same patient failed")
			}
			if ok, _ := tx.BindSession(ctx, mine.ID, other); ok {
				t.Error("a bound session was rebound to another patient")
			}
			got, _, _ := tx.SessionByID(ctx, mine.ID)
			if got.State != domain.Bound || got.Patient != patient {
				t.Errorf("%+v", got)
			}
			return nil
		}))
		// The same patient id at another clinic has a session of their own there.
		must(t, s.InTx(ctx, b, func(tx ports.Tx) error {
			elsewhere = session(t, b, t0)
			if err := tx.InsertSession(ctx, elsewhere); err != nil {
				return err
			}
			ok, err := tx.BindSession(ctx, elsewhere.ID, patient)
			if err != nil || !ok {
				t.Fatalf("%v, %v", ok, err)
			}
			return nil
		}))

		var ended []ids.ID
		must(t, s.InTx(ctx, a, func(tx ports.Tx) (err error) {
			ended, err = tx.EndPatientSessions(ctx, patient, t0.Add(time.Hour), domain.EndPhoneChanged)
			return err
		}))
		if len(ended) != 2 || !(ended[0] == mine.ID && ended[1] == mine2.ID || ended[0] == mine2.ID && ended[1] == mine.ID) {
			t.Errorf("ended %v", ended)
		}
		check := func(clinic ids.ID, id ids.ID, state domain.SessionState) {
			t.Helper()
			must(t, s.InTx(ctx, clinic, func(tx ports.Tx) error {
				got, _, _ := tx.SessionByID(ctx, id)
				if got.State != state {
					t.Errorf("session %s is %s, want %s", id, got.State, state)
				}
				return nil
			}))
		}
		check(a, mine.ID, domain.Ended)
		check(a, mine2.ID, domain.Ended)
		check(a, theirs.ID, domain.Bound)
		check(a, unbound.ID, domain.PhoneVerified)
		check(b, elsewhere.ID, domain.Bound) // another clinic's session for the same patient id
		// Nothing left to end.
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			again, err := tx.EndPatientSessions(ctx, patient, t0.Add(time.Hour), domain.EndMerged)
			if err != nil || len(again) != 0 {
				t.Errorf("%v, %v", again, err)
			}
			return nil
		}))
	})
}

// The row lock on the newest code is what makes five tries five, however many arrive at once.
func TestStoreCountsConcurrentTriesOneAfterAnother(t *testing.T) {
	try := func(t *testing.T, s ports.Store, a ids.ID, matched func(i int) bool, workers int) (accepted int, final domain.Challenge) {
		ctx := t.Context()
		phone := hash(t)
		c := challenge(t, a, phone, t0)
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error { return tx.InsertChallenge(ctx, c) }))
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := s.InTx(ctx, a, func(tx ports.Tx) error {
					got, ok, err := tx.LatestChallenge(ctx, phone)
					if err != nil || !ok {
						return errors.New("the code vanished")
					}
					next, res := got.Try(t0.Add(time.Second), matched(i))
					if res == domain.CodeAccepted {
						mu.Lock()
						accepted++
						mu.Unlock()
					}
					if res == domain.CodeClosed {
						return nil
					}
					return tx.SaveChallenge(ctx, next)
				})
				if err != nil {
					t.Errorf("worker %d: %v", i, err)
				}
			}()
		}
		wg.Wait()
		must(t, s.InTx(ctx, a, func(tx ports.Tx) error {
			final, _, _ = tx.LatestChallenge(ctx, phone)
			return nil
		}))
		return accepted, final
	}
	eachStore(t, func(t *testing.T, s ports.Store, a, _ ids.ID) {
		if n, c := try(t, s, a, func(int) bool { return true }, 20); n != 1 || c.Attempts != 1 || c.ConsumedAt.IsZero() {
			t.Errorf("twenty right codes at once: %d accepted, %d tries, used %v", n, c.Attempts, !c.ConsumedAt.IsZero())
		}
		if n, c := try(t, s, a, func(int) bool { return false }, 20); n != 0 || c.Attempts != 5 {
			t.Errorf("twenty wrong codes at once: %d accepted, %d tries recorded (want 5)", n, c.Attempts)
		}
	})
}

// ---- the database itself ----

func (e env) inClinic(t *testing.T, clinic ids.ID, fn func(tx pgx.Tx) error) error {
	t.Helper()
	return tenant.InTx(tenant.With(t.Context(), clinic), e.app, fn)
}

func sqlState(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

func TestTheAPIRoleMayOnlyChangeTheColumnsSignInChanges(t *testing.T) {
	e := newEnv(t)
	clinic := ids.New()
	e.cleanClinics(t, clinic)
	store := &postgres.Store{Pool: e.app}
	sess, c := session(t, clinic, t0), challenge(t, clinic, hash(t), t0)
	must(t, store.InTx(t.Context(), clinic, func(tx ports.Tx) error {
		if err := tx.InsertSession(t.Context(), sess); err != nil {
			return err
		}
		return tx.InsertChallenge(t.Context(), c)
	}))

	const insufficient = "42501"
	for name, sql := range map[string]string{
		"delete a session":          `DELETE FROM identity.patient_session`,
		"delete a code":             `DELETE FROM identity.otp_challenge`,
		"change a cookie hash":      `UPDATE identity.patient_session SET token_hash = '\x00'`,
		"change a session's phone":  `UPDATE identity.patient_session SET phone_hash = '\x00'`,
		"change a session's clinic": `UPDATE identity.patient_session SET clinic_id = gen_random_uuid()`,
		"lengthen a session":        `UPDATE identity.patient_session SET expires_at = expires_at + interval '1 day'`,
		"change a code's hash":      `UPDATE identity.otp_challenge SET code_hash = '\x00'`,
		"extend a code":             `UPDATE identity.otp_challenge SET expires_at = expires_at + interval '1 hour'`,
		"allow more tries":          `UPDATE identity.otp_challenge SET max_attempts = 100`,
		"delete a rate event":       ``, // allowed, listed below
		"change an outbox event":    `UPDATE identity.outbox SET type = 'x.y'`,
		"read the outbox":           `SELECT * FROM identity.outbox`,
		"delete from the outbox":    `DELETE FROM identity.outbox`,
		"write to the staff table":  `INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status) VALUES (gen_random_uuid(), 'x', '\x00', '\x00', 'x', 'ACTIVE')`,
		"write to the membership":   `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES (gen_random_uuid(), gen_random_uuid(), 'OWNER')`,
	} {
		if sql == "" {
			continue
		}
		err := e.inClinic(t, clinic, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), sql)
			return err
		})
		if sqlState(err) != insufficient {
			t.Errorf("%s: got %v, want a refusal for lack of privilege", name, err)
		}
	}
	// What sign-in does change is allowed.
	for name, sql := range map[string]string{
		"count a try":     `UPDATE identity.otp_challenge SET attempts = attempts + 1, consumed_at = now()`,
		"touch a session": `UPDATE identity.patient_session SET last_seen_at = now()`,
		"end a session":   `UPDATE identity.patient_session SET state = 'ENDED', ended_at = now(), end_reason = 'SIGN_OUT'`,
	} {
		if err := e.inClinic(t, clinic, func(tx pgx.Tx) error { _, err := tx.Exec(t.Context(), sql); return err }); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheDatabaseHoldsTheReturnAddressToTheSameRulesAsTheCode(t *testing.T) {
	e := newEnv(t)
	clinic := ids.New()
	e.cleanClinics(t, clinic)
	insert := func(returnTo any) error {
		return e.inClinic(t, clinic, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, code_hash, return_to, expires_at)
				VALUES ($1, $2, $3, $4, $5, now() + interval '10 minutes')`, ids.New(), clinic, hash(t), hash(t), returnTo)
			return err
		})
	}
	for _, ok := range []any{nil, "/", "/shifa", "/shifa/health-history?step=2&x=%20y", "/" + strings.Repeat("a", 199)} {
		if err := insert(ok); err != nil {
			t.Errorf("%v refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "shifa", "//evil.example", "/\\evil.example", "https://evil.example", "/a/https://evil", "/a b", "/a\tb", "/é", "/a\\b", "/" + strings.Repeat("a", 200)} {
		if err := insert(bad); sqlState(err) != "23514" {
			t.Errorf("%q: got %v, want a check violation", bad, err)
		}
	}
	// And the Go rule and the database rule agree on every one of them.
	for _, v := range []string{"/", "/shifa", "/a b", "//x", "/\\x", "https://x", "/a/https://x", "/é", "/" + strings.Repeat("a", 199), "/" + strings.Repeat("a", 200)} {
		_, goOK := domain.ParseReturnTo(v)
		dbOK := insert(v) == nil
		if goOK != dbOK {
			t.Errorf("%q: the code says %v, the database says %v", v, goOK, dbOK)
		}
	}
}

func TestAnEndedSessionAlwaysSaysWhy(t *testing.T) {
	e := newEnv(t)
	clinic := ids.New()
	e.cleanClinics(t, clinic)
	insert := func(state string, endedAt, reason any) error {
		return e.inClinic(t, clinic, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, ended_at, end_reason, expires_at)
				VALUES ($1, $2, $3, $4, $5, '\x00', $6, $7, now() + interval '2 hours')`, ids.New(), clinic, hash(t), state, hash(t), endedAt, reason)
			return err
		})
	}
	if err := insert("ENDED", time.Now(), "SIGN_OUT"); err != nil {
		t.Errorf("a proper ending: %v", err)
	}
	for name, err := range map[string]error{
		"ended with no reason":   insert("ENDED", time.Now(), nil),
		"a reason but not ended": insert("PHONE_VERIFIED", nil, "SIGN_OUT"),
		"a reason from nowhere":  insert("ENDED", time.Now(), "BORED"),
		"ended with no time":     insert("ENDED", nil, "IDLE"),
	} {
		if sqlState(err) != "23514" {
			t.Errorf("%s: got %v, want a check violation", name, err)
		}
	}
}

func TestEveryScopeTheCodeKnowsTheDatabaseKnows(t *testing.T) {
	e := newEnv(t)
	for _, scope := range domain.Scopes {
		key := e.key(t)
		if _, err := e.owner.Exec(context.Background(), `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ($1, $2, now())`, string(scope), key); err != nil {
			t.Errorf("scope %s: %v", scope, err)
		}
	}
	if _, err := e.owner.Exec(context.Background(), `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('made_up', $1, now())`, e.key(t)); sqlState(err) != "23514" {
		t.Errorf("an unknown scope: %v", err)
	}
}

func TestEventsGoToTheOutboxWithTheChangeThatCausedThem(t *testing.T) {
	e := newEnv(t)
	clinic := ids.New()
	e.cleanClinics(t, clinic)
	w, err := outbox.NewWriter("identity", clock.System{})
	must(t, err)
	events := &postgres.Events{Writer: w}
	ctx := t.Context()
	count := func() (n int, typ string, payload string) {
		_ = e.owner.QueryRow(ctx, `SELECT count(*), coalesce(max(type), ''), coalesce(max(payload::text), '') FROM identity.outbox WHERE clinic_id = $1`, clinic).Scan(&n, &typ, &payload)
		return
	}

	boom := errors.New("boom")
	err = db.InTx(ctx, e.app, func(tx pgx.Tx) error {
		if err := events.Raise(ctx, tx, ports.Event{Type: ports.EventDOBLocked, Clinic: clinic, Payload: domain.DOBLocked{At: t0}}); err != nil {
			return err
		}
		return boom
	})
	if n, _, _ := count(); !errors.Is(err, boom) || n != 0 {
		t.Fatalf("an event of a rolled-back change was kept: %d, %v", n, err)
	}

	must(t, db.InTx(ctx, e.app, func(tx pgx.Tx) error {
		return events.Raise(ctx, tx, ports.Event{Type: ports.EventCodeBudgetThreshold, Clinic: clinic,
			Payload: domain.CodeBudgetThreshold{Percent: 80, Day: "2026-12-10", Used: 7, Limit: 8}})
	}))
	n, typ, payload := count()
	if n != 1 || typ != "identity.code_budget_threshold" || !strings.Contains(payload, `"percent": 80`) || !strings.Contains(payload, "2026-12-10") {
		t.Errorf("%d events, type %q, payload %s", n, typ, payload)
	}

	// An event with no clinic, or with a type the relay could not route, is refused.
	for name, ev := range map[string]ports.Event{
		"no clinic":  {Type: ports.EventAuthAnomaly, Payload: domain.AuthAnomaly{Signal: "otp_ip", At: t0}},
		"a bad type": {Type: "Not A Type", Clinic: clinic},
	} {
		err := db.InTx(ctx, e.app, func(tx pgx.Tx) error { return events.Raise(ctx, tx, ev) })
		if err == nil {
			t.Errorf("%s: raised", name)
		}
	}
	if err := (&postgres.Events{}).Raise(ctx, nil, ports.Event{}); err == nil {
		t.Error("a missing writer did not fail")
	}
}
