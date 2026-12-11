package postgres_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

var staffT0 = time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)

// eachStaffStore runs one set of expectations against the in-memory store and the real database as
// the API's role, with two clinics and the people made so far removed when the test ends.
func eachStaffStore(t *testing.T, run func(t *testing.T, s ports.StaffStore, a, b ids.ID)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) { run(t, fake.NewStaffStore(), ids.New(), ids.New()) })
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		a, b := ids.New(), ids.New()
		t.Cleanup(func() {
			ctx := context.Background()
			clinics := []ids.ID{a, b}
			// Sessions and memberships point at people, so they go first.
			_, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_session WHERE user_id IN (SELECT id FROM identity.staff_user WHERE keycloak_sub LIKE 'test-%')`)
			_, _ = e.owner.Exec(ctx, `DELETE FROM identity.membership WHERE clinic_id = ANY($1) OR user_id IN (SELECT id FROM identity.staff_user WHERE keycloak_sub LIKE 'test-%')`, clinics)
			_, _ = e.owner.Exec(ctx, `DELETE FROM identity.invitation WHERE clinic_id = ANY($1)`, clinics)
			_, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_login WHERE nonce LIKE 'test-%'`)
			_, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_user WHERE keycloak_sub LIKE 'test-%'`)
		})
		run(t, &postgres.StaffStore{Pool: e.app}, a, b)
	})
}

func newUser(t *testing.T, s ports.StaffStore, name string) domain.StaffUser {
	t.Helper()
	u := domain.StaffUser{ID: ids.New(), Subject: "test-" + ids.New().String(), DisplayName: name, Status: domain.StaffActive, LastLoginAt: staffT0}
	err := s.InTx(context.Background(), ids.ID{}, func(tx ports.StaffTx) error {
		return tx.SaveUser(context.Background(), u, hash(t), []byte("sealed:"+name))
	})
	must(t, err)
	return u
}

func TestStaffStoreUsersAndSessionsRoundTrip(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, _ ids.ID) {
		ctx := context.Background()
		u := newUser(t, s, "Wanjiru")
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, ok, err := tx.UserBySubject(ctx, u.Subject)
			if err != nil || !ok || got.ID != u.ID || got.DisplayName != "Wanjiru" || got.Status != domain.StaffActive || !got.LastLoginAt.Equal(staffT0) {
				t.Errorf("UserBySubject = %+v, %v, %v", got, ok, err)
			}
			if _, ok, _ := tx.UserBySubject(ctx, "nobody"); ok {
				t.Error("found a person who does not exist")
			}
			if _, ok, _ := tx.UserByID(ctx, ids.New()); ok {
				t.Error("found a person by an id nobody has")
			}
			// Changing only the status keeps the stored address.
			got.Status = domain.StaffDeactivate
			return tx.SaveUser(ctx, got, nil, nil)
		}))
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, _, _ := tx.UserByID(ctx, u.ID)
			if got.Status != domain.StaffDeactivate {
				t.Errorf("status = %s", got.Status)
			}
			return nil
		}))

		token := hash(t)
		sess := domain.NewStaffSession(ids.New(), u.ID, token, staffT0, staffT0.Add(-time.Minute), true)
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error { return tx.InsertSession(ctx, sess) }))
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, ok, err := tx.SessionByToken(ctx, token)
			if err != nil || !ok || got.ID != sess.ID || got.UserID != u.ID || !got.ActiveClinic.IsZero() || got.Ended || !got.MFA ||
				!got.AuthenticatedAt.Equal(staffT0.Add(-time.Minute)) || !got.ExpiresAt.Equal(staffT0.Add(domain.StaffAbsoluteLimit)) {
				t.Errorf("SessionByToken = %+v, %v, %v", got, ok, err)
			}
			if _, ok, _ := tx.SessionByToken(ctx, hash(t)); ok {
				t.Error("found a session for a cookie nobody has")
			}
			// Touch moves forward, never back.
			if err := tx.TouchSession(ctx, sess.ID, staffT0.Add(5*time.Minute)); err != nil {
				return err
			}
			if err := tx.TouchSession(ctx, sess.ID, staffT0.Add(2*time.Minute)); err != nil {
				return err
			}
			got, _, _ = tx.SessionByToken(ctx, token)
			if !got.LastSeenAt.Equal(staffT0.Add(5 * time.Minute)) {
				t.Errorf("last seen = %v", got.LastSeenAt)
			}
			if err := tx.ChooseClinic(ctx, sess.ID, a); err != nil {
				return err
			}
			got, _, _ = tx.SessionByToken(ctx, token)
			if got.ActiveClinic != a {
				t.Errorf("active clinic = %v", got.ActiveClinic)
			}
			return nil
		}))
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			ended, err := tx.EndSession(ctx, sess.ID, staffT0.Add(6*time.Minute), domain.StaffSignedOut)
			if err != nil || !ended {
				t.Errorf("EndSession = %v, %v", ended, err)
			}
			again, err := tx.EndSession(ctx, sess.ID, staffT0.Add(7*time.Minute), domain.StaffRemoved)
			if err != nil || again {
				t.Errorf("a second EndSession = %v, %v", again, err)
			}
			got, _, _ := tx.SessionByToken(ctx, token)
			if !got.Ended || got.Usable(staffT0.Add(8*time.Minute)) {
				t.Errorf("ended session = %+v", got)
			}
			// A touch after the end does not bring it back.
			_ = tx.TouchSession(ctx, sess.ID, staffT0.Add(9*time.Minute))
			got, _, _ = tx.SessionByToken(ctx, token)
			if !got.LastSeenAt.Equal(staffT0.Add(5 * time.Minute)) {
				t.Errorf("an ended session was touched: %v", got.LastSeenAt)
			}
			return nil
		}))
	})
}

func TestStaffStoreEndsASessionsOfOnePersonAtOneClinicOrAll(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, b ids.ID) {
		ctx := context.Background()
		u, other := newUser(t, s, "One"), newUser(t, s, "Two")
		mk := func(user ids.ID, clinic ids.ID) []byte {
			tok := hash(t)
			sess := domain.NewStaffSession(ids.New(), user, tok, staffT0, staffT0, true)
			sess.ActiveClinic = clinic
			must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error { return tx.InsertSession(ctx, sess) }))
			return tok
		}
		atA, atB, none, theirs := mk(u.ID, a), mk(u.ID, b), mk(u.ID, ids.ID{}), mk(other.ID, a)
		ended := func(tok []byte) bool {
			var e bool
			must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
				got, _, err := tx.SessionByToken(ctx, tok)
				e = got.Ended
				return err
			}))
			return e
		}
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			n, err := tx.EndUserSessions(ctx, u.ID, a, staffT0, domain.StaffRoleChanged)
			if err != nil || n != 1 {
				t.Errorf("ending at clinic a: %d, %v", n, err)
			}
			return nil
		}))
		if !ended(atA) || ended(atB) || ended(none) || ended(theirs) {
			t.Error("ending a person's sessions at one clinic touched others")
		}
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			n, err := tx.EndUserSessions(ctx, u.ID, ids.ID{}, staffT0, domain.StaffDeactivated)
			if err != nil || n != 2 {
				t.Errorf("ending everywhere: %d, %v", n, err)
			}
			return nil
		}))
		if !ended(atB) || !ended(none) || ended(theirs) {
			t.Error("ending a person's sessions everywhere missed one or touched another person's")
		}
	})
}

func TestStaffStoreMembershipsAreRolesPerClinicThatAreSetNotAdded(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, b ids.ID) {
		ctx := context.Background()
		u := newUser(t, s, "Amina")
		put := func(clinic ids.ID, m domain.Membership) error {
			return s.InTx(ctx, clinic, func(tx ports.StaffTx) error { return tx.PutMembership(ctx, m, ids.New(), staffT0) })
		}
		get := func(clinic ids.ID) (domain.Membership, bool) {
			var m domain.Membership
			var ok bool
			must(t, s.InTx(ctx, clinic, func(tx ports.StaffTx) error {
				var err error
				m, ok, err = tx.MembershipOf(ctx, u.ID)
				return err
			}))
			return m, ok
		}
		if _, ok := get(a); ok {
			t.Error("a membership before any was made")
		}
		must(t, put(a, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Owner, domain.Admin, domain.Doctor}, ClinicWideClinical: true}))
		must(t, put(b, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Nurse}, ClinicalAccess: true}))
		m, ok := get(a)
		want := []domain.Role{domain.Admin, domain.Doctor, domain.Owner}
		if !ok || !slices.Equal(m.Roles, want) || !m.ClinicWideClinical || m.ClinicalAccess {
			t.Errorf("clinic a = %+v, %v", m, ok)
		}
		if m, ok := get(b); !ok || !slices.Equal(m.Roles, []domain.Role{domain.Nurse}) || !m.ClinicalAccess || m.ClinicWideClinical {
			t.Errorf("clinic b = %+v, %v", m, ok)
		}

		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, err := tx.ClinicsOf(ctx, u.ID)
			if err != nil || len(got) != 2 {
				t.Fatalf("ClinicsOf = %+v, %v", got, err)
			}
			for _, c := range got {
				switch c.Clinic {
				case a:
					if !slices.Equal(c.Roles, want) {
						t.Errorf("roles at a = %v", c.Roles)
					}
				case b:
					if !slices.Equal(c.Roles, []domain.Role{domain.Nurse}) {
						t.Errorf("roles at b = %v", c.Roles)
					}
				default:
					t.Errorf("a clinic nobody works at: %v", c.Clinic)
				}
			}
			other, _ := tx.ClinicsOf(ctx, ids.New())
			if len(other) != 0 {
				t.Errorf("clinics of a stranger = %+v", other)
			}
			return nil
		}))

		// Setting replaces: the doctor and owner roles go, the switch goes with the role it belonged to.
		must(t, put(a, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Admin}}))
		if m, _ := get(a); !slices.Equal(m.Roles, []domain.Role{domain.Admin}) || m.ClinicWideClinical {
			t.Errorf("after narrowing = %+v", m)
		}
		// A role that comes back is held again.
		must(t, put(a, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Admin, domain.Owner}}))
		if m, _ := get(a); !slices.Equal(m.Roles, []domain.Role{domain.Admin, domain.Owner}) {
			t.Errorf("after restoring = %+v", m)
		}
		// Removing every role leaves nothing, and ClinicsOf stops listing the clinic.
		must(t, put(a, domain.Membership{User: u.ID}))
		if _, ok := get(a); ok {
			t.Error("a membership with no roles is still found")
		}
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, _ := tx.ClinicsOf(ctx, u.ID)
			if len(got) != 1 || got[0].Clinic != b {
				t.Errorf("ClinicsOf after removal = %+v", got)
			}
			return nil
		}))
		// The rules of the role switches hold in the store too.
		if err := put(a, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Doctor}, ClinicalAccess: true}); !errors.Is(err, domain.ErrBadRoles) {
			t.Errorf("a nurse switch on a doctor: %v", err)
		}
		if err := put(a, domain.Membership{User: ids.New(), Roles: []domain.Role{domain.Nurse}}); err == nil {
			t.Error("a membership for a person who does not exist")
		}
	})
}

func TestStaffStoreClinicCallsNeedAClinicAndSeeOnlyThatClinic(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, b ids.ID) {
		ctx := context.Background()
		u := newUser(t, s, "Otieno")
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			return tx.PutMembership(ctx, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Reception}}, u.ID, staffT0)
		}))
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			if _, _, err := tx.MembershipOf(ctx, u.ID); err == nil {
				t.Error("MembershipOf worked with no clinic")
			}
			if _, err := tx.Members(ctx); err == nil {
				t.Error("Members worked with no clinic")
			}
			if _, err := tx.ActiveOwners(ctx); err == nil {
				t.Error("ActiveOwners worked with no clinic")
			}
			return nil
		}))
		must(t, s.InTx(ctx, b, func(tx ports.StaffTx) error {
			if _, ok, _ := tx.MembershipOf(ctx, u.ID); ok {
				t.Error("clinic b sees clinic a's membership")
			}
			if m, _ := tx.Members(ctx); len(m) != 0 {
				t.Errorf("clinic b lists %+v", m)
			}
			return nil
		}))
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			m, err := tx.Members(ctx)
			if err != nil || len(m) != 1 || m[0].User.ID != u.ID || string(m[0].EmailSealed) != "sealed:Otieno" || !slices.Equal(m[0].Membership.Roles, []domain.Role{domain.Reception}) {
				t.Errorf("Members = %+v, %v", m, err)
			}
			return nil
		}))
	})
}

func TestStaffStoreSignInInFlightIsUsedOnceAndExpires(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, _ ids.ID) {
		ctx := context.Background()
		mk := func(returnTo string, clinic, inv ids.ID) domain.StaffLogin {
			return domain.StaffLogin{ID: ids.New(), StateHash: hash(t), Nonce: "test-nonce", Verifier: "verifier", ReturnTo: returnTo,
				InviteClinic: clinic, InvitationID: inv, CreatedAt: staffT0, ExpiresAt: staffT0.Add(domain.LoginLifetime)}
		}
		plain, invite := mk("/staff/team", ids.ID{}, ids.ID{}), mk("", a, ids.New())
		for _, l := range []domain.StaffLogin{plain, invite} {
			l := l
			must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error { return tx.InsertLogin(ctx, l) }))
		}
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			got, ok, err := tx.TakeLogin(ctx, plain.StateHash, staffT0.Add(time.Minute))
			if err != nil || !ok || got.ID != plain.ID || got.ReturnTo != "/staff/team" || got.Verifier != "verifier" || !got.InviteClinic.IsZero() {
				t.Errorf("TakeLogin = %+v, %v, %v", got, ok, err)
			}
			if _, ok, _ := tx.TakeLogin(ctx, plain.StateHash, staffT0.Add(time.Minute)); ok {
				t.Error("a state was used twice")
			}
			got, ok, _ = tx.TakeLogin(ctx, invite.StateHash, staffT0.Add(time.Minute))
			if !ok || got.InviteClinic != a || got.InvitationID != invite.InvitationID || got.ReturnTo != "" {
				t.Errorf("the invitation visit = %+v, %v", got, ok)
			}
			return nil
		}))
		late := mk("", ids.ID{}, ids.ID{})
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error { return tx.InsertLogin(ctx, late) }))
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			if _, ok, _ := tx.TakeLogin(ctx, late.StateHash, staffT0.Add(domain.LoginLifetime+time.Second)); ok {
				t.Error("an expired visit was returned")
			}
			if _, ok, _ := tx.TakeLogin(ctx, late.StateHash, staffT0); ok {
				t.Error("an expired visit was still there to take")
			}
			return nil
		}))
	})
}

func TestStaffStoreInvitationsAreFoundByTokenAreForOneClinicAndWorkOnce(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, b ids.ID) {
		ctx := context.Background()
		inv := domain.NewInvitation(ids.New(), a, hash(t), domain.Doctor, hash(t), ids.New(), staffT0)
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error { return tx.InsertInvitation(ctx, inv, []byte("sealed")) }))
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			for name, find := range map[string]func() (domain.Invitation, bool, error){
				"by id":    func() (domain.Invitation, bool, error) { return tx.InvitationByID(ctx, inv.ID) },
				"by token": func() (domain.Invitation, bool, error) { return tx.InvitationByTokenHash(ctx, inv.TokenHash) },
				"open": func() (domain.Invitation, bool, error) {
					return tx.OpenInvitationFor(ctx, inv.EmailHash, domain.Doctor, staffT0.Add(time.Hour))
				},
			} {
				got, ok, err := find()
				if err != nil || !ok || got.ID != inv.ID || got.Clinic != a || got.Role != domain.Doctor || !got.AcceptedAt.IsZero() ||
					!got.ExpiresAt.Equal(inv.ExpiresAt) || !slices.Equal(got.TokenHash, inv.TokenHash) {
					t.Errorf("%s = %+v, %v, %v", name, got, ok, err)
				}
			}
			if _, ok, _ := tx.OpenInvitationFor(ctx, inv.EmailHash, domain.Nurse, staffT0); ok {
				t.Error("an open invitation for another role")
			}
			if _, ok, _ := tx.OpenInvitationFor(ctx, inv.EmailHash, domain.Doctor, inv.ExpiresAt.Add(time.Second)); ok {
				t.Error("an expired invitation is open")
			}
			return nil
		}))
		must(t, s.InTx(ctx, b, func(tx ports.StaffTx) error {
			if _, ok, _ := tx.InvitationByTokenHash(ctx, inv.TokenHash); ok {
				t.Error("clinic b found clinic a's invitation")
			}
			if _, ok, _ := tx.InvitationByID(ctx, inv.ID); ok {
				t.Error("clinic b found clinic a's invitation by id")
			}
			if won, _ := tx.AcceptInvitation(ctx, inv.ID, staffT0); won {
				t.Error("clinic b accepted clinic a's invitation")
			}
			return nil
		}))
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			if won, err := tx.AcceptInvitation(ctx, inv.ID, inv.ExpiresAt.Add(time.Second)); err != nil || won {
				t.Errorf("accepting after expiry = %v, %v", won, err)
			}
			if won, err := tx.AcceptInvitation(ctx, inv.ID, staffT0.Add(time.Hour)); err != nil || !won {
				t.Errorf("accepting = %v, %v", won, err)
			}
			if won, _ := tx.AcceptInvitation(ctx, inv.ID, staffT0.Add(2*time.Hour)); won {
				t.Error("accepted twice")
			}
			if _, ok, _ := tx.OpenInvitationFor(ctx, inv.EmailHash, domain.Doctor, staffT0); ok {
				t.Error("an accepted invitation is still open")
			}
			got, _, _ := tx.InvitationByID(ctx, inv.ID)
			if !got.AcceptedAt.Equal(staffT0.Add(time.Hour)) {
				t.Errorf("accepted at %v", got.AcceptedAt)
			}
			return nil
		}))
		// A token is unique across clinics, so a link names one invitation.
		dup := domain.NewInvitation(ids.New(), a, hash(t), domain.Nurse, inv.TokenHash, ids.New(), staffT0)
		if err := s.InTx(ctx, a, func(tx ports.StaffTx) error { return tx.InsertInvitation(ctx, dup, []byte("x")) }); err == nil {
			t.Error("a second invitation with the same token was stored")
		}
	})
}

func TestStaffStoreOfTwoPeopleRacingForOneInvitationExactlyOneWins(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, _ ids.ID) {
		ctx := context.Background()
		inv := domain.NewInvitation(ids.New(), a, hash(t), domain.Nurse, hash(t), ids.New(), staffT0)
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error { return tx.InsertInvitation(ctx, inv, []byte("sealed")) }))
		const racers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = s.InTx(ctx, a, func(tx ports.StaffTx) error {
					won, err := tx.AcceptInvitation(ctx, inv.ID, staffT0.Add(time.Minute))
					if won {
						mu.Lock()
						wins++
						mu.Unlock()
					}
					return err
				})
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Errorf("%d racers won, want 1", wins)
		}
	})
}

func TestStaffStoreActiveOwnersAreListedAndLocked(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, b ids.ID) {
		ctx := context.Background()
		o1, o2, admin := newUser(t, s, "O1"), newUser(t, s, "O2"), newUser(t, s, "A")
		for clinic, roles := range map[ids.ID]map[ids.ID][]domain.Role{
			a: {o1.ID: {domain.Owner, domain.Admin}, admin.ID: {domain.Admin}},
			b: {o2.ID: {domain.Owner}},
		} {
			for user, rs := range roles {
				must(t, s.InTx(ctx, clinic, func(tx ports.StaffTx) error {
					return tx.PutMembership(ctx, domain.Membership{User: user, Roles: rs}, user, staffT0)
				}))
			}
		}
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			got, err := tx.ActiveOwners(ctx)
			if err != nil || len(got) != 1 || got[0] != o1.ID {
				t.Errorf("owners of a = %v, %v", got, err)
			}
			return nil
		}))
	})
}

// Two changes that each leave one owner must not both pass: the second waits for the first's lock
// and then sees one owner. The in-memory store serialises everything, so this is the database's.
func TestStaffStoreActiveOwnersLockSerialisesCompetingChanges(t *testing.T) {
	e := newEnv(t)
	s := &postgres.StaffStore{Pool: e.app}
	ctx := context.Background()
	a := ids.New()
	t.Cleanup(func() {
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.membership WHERE clinic_id = $1`, a)
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_user WHERE keycloak_sub LIKE 'test-%'`)
	})
	o1, o2 := newUser(t, s, "O1"), newUser(t, s, "O2")
	for _, u := range []domain.StaffUser{o1, o2} {
		must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
			return tx.PutMembership(ctx, domain.Membership{User: u.ID, Roles: []domain.Role{domain.Owner}}, u.ID, staffT0)
		}))
	}
	demote := func(who ids.ID) error {
		return s.InTx(ctx, a, func(tx ports.StaffTx) error {
			owners, err := tx.ActiveOwners(ctx)
			if err != nil {
				return err
			}
			time.Sleep(150 * time.Millisecond) // the other change is now waiting on the lock
			if !domain.OwnerSurvives(owners, who, nil) {
				return domain.ErrLastOwner
			}
			return tx.PutMembership(ctx, domain.Membership{User: who}, who, staffT0)
		})
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, who := range []ids.ID{o1.ID, o2.ID} {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = demote(who) }()
	}
	wg.Wait()
	failed := 0
	for _, err := range errs {
		if errors.Is(err, domain.ErrLastOwner) {
			failed++
		} else if err != nil {
			t.Errorf("unexpected: %v", err)
		}
	}
	if failed != 1 {
		t.Errorf("%d of two competing demotions were refused, want exactly 1 (errs %v)", failed, errs)
	}
	must(t, s.InTx(ctx, a, func(tx ports.StaffTx) error {
		got, _ := tx.ActiveOwners(ctx)
		if len(got) != 1 {
			t.Errorf("owners left = %d", len(got))
		}
		return nil
	}))
}

func TestStaffStoreRollsBackAFailedTransaction(t *testing.T) {
	eachStaffStore(t, func(t *testing.T, s ports.StaffStore, a, _ ids.ID) {
		ctx := context.Background()
		boom := errors.New("boom")
		u := domain.StaffUser{ID: ids.New(), Subject: "test-" + ids.New().String(), DisplayName: "Gone", Status: domain.StaffActive}
		err := s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			if err := tx.SaveUser(ctx, u, hash(t), []byte("x")); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		must(t, s.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
			if _, ok, _ := tx.UserByID(ctx, u.ID); ok {
				t.Error("a failed transaction left a person behind")
			}
			return nil
		}))
		_ = a
	})
}
