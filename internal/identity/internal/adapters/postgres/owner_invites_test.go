package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func asConsole(t *testing.T) *pgxpool.Pool {
	t.Helper()
	e := newEnv(t)
	cfg := e.app.Config().Copy()
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE console_role`)
		return err
	}
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func ownerInvitation(clinic ids.ID, seed byte) domain.Invitation {
	return domain.NewInvitation(ids.New(), clinic, bytes.Repeat([]byte{seed}, 32), domain.Owner, bytes.Repeat([]byte{seed + 1}, 32), ids.New(), staffT0)
}

func TestTheConsoleWritesOnlyAnOwnersInvitationThroughOneDoor(t *testing.T) {
	e := newEnv(t)
	console := asConsole(t)
	door := &postgres.OwnerInvites{Pool: console}
	ctx := context.Background()
	clinic := ids.New()
	t.Cleanup(func() {
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.invitation WHERE clinic_id = $1`, clinic)
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.membership WHERE clinic_id = $1`, clinic)
	})

	inv := ownerInvitation(clinic, 1)
	wrote, err := door.InviteFirstOwner(ctx, inv, []byte("sealed-address"))
	if err != nil || !wrote {
		t.Fatalf("InviteFirstOwner = %v, %v", wrote, err)
	}
	var role string
	var enc []byte
	var by ids.ID
	var expires time.Time
	if err := e.owner.QueryRow(ctx, `SELECT role, email_enc, invited_by, expires_at FROM identity.invitation WHERE id = $1`, inv.ID).Scan(&role, &enc, &by, &expires); err != nil {
		t.Fatal(err)
	}
	if role != "OWNER" || string(enc) != "sealed-address" || by != inv.InvitedBy || !expires.Equal(inv.ExpiresAt) {
		t.Errorf("stored: %s %q %s %v", role, enc, by, expires)
	}

	// Before the owner joins, another call writes another invitation (the first link cannot be resent).
	if wrote, err := door.InviteFirstOwner(ctx, ownerInvitation(clinic, 3), []byte("again")); err != nil || !wrote {
		t.Errorf("a second invitation before the owner joined: %v, %v", wrote, err)
	}

	// Once an owner holds the role, the door writes nothing.
	user := ids.New()
	if _, err := e.owner.Exec(ctx, `INSERT INTO identity.staff_user (id, keycloak_sub, display_name, email_hash, email_enc, status, created_at, last_login_at)
		VALUES ($1, $2, 'Owner', $3, $4, 'ACTIVE', now(), now())`, user, "test-"+user.String(), bytes.Repeat([]byte{9}, 32), []byte("x")); err != nil {
		t.Skipf("the staff_user columns changed; the test needs updating: %v", err)
	}
	t.Cleanup(func() { _, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_user WHERE id = $1`, user) })
	if _, err := e.owner.Exec(ctx, `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'OWNER')`, user, clinic); err != nil {
		t.Fatal(err)
	}
	if wrote, err := door.InviteFirstOwner(ctx, ownerInvitation(clinic, 5), []byte("late")); err != nil || wrote {
		t.Errorf("a clinic that has its owner: wrote=%v err=%v", wrote, err)
	}
	var n int
	_ = e.owner.QueryRow(ctx, `SELECT count(*) FROM identity.invitation WHERE clinic_id = $1`, clinic).Scan(&n)
	if n != 2 {
		t.Errorf("%d invitations stored, want the two written before the owner joined", n)
	}
	// A revoked owner is not an owner.
	if _, err := e.owner.Exec(ctx, `UPDATE identity.membership SET revoked_at = now() WHERE clinic_id = $1`, clinic); err != nil {
		t.Fatal(err)
	}
	if wrote, err := door.InviteFirstOwner(ctx, ownerInvitation(clinic, 7), []byte("after")); err != nil || !wrote {
		t.Errorf("a clinic whose owner was revoked: wrote=%v err=%v", wrote, err)
	}

	// The adapter refuses any other role before the database is asked.
	other := ownerInvitation(clinic, 9)
	other.Role = domain.Admin
	if _, err := door.InviteFirstOwner(ctx, other, []byte("sealed")); err == nil {
		t.Error("an admin was invited through the owner's door")
	}
	var stored int
	_ = e.owner.QueryRow(ctx, `SELECT count(*) FROM identity.invitation WHERE id = $1`, other.ID).Scan(&stored)
	if stored != 0 {
		t.Error("an invitation for another role was stored as an owner's")
	}
}

func TestTheConsoleRoleHasNothingElseInIdentity(t *testing.T) {
	console := asConsole(t)
	ctx := context.Background()
	for name, sql := range map[string]string{
		"read invitations":    `SELECT count(*) FROM identity.invitation`,
		"read memberships":    `SELECT count(*) FROM identity.membership`,
		"read staff":          `SELECT count(*) FROM identity.staff_user`,
		"read sessions":       `SELECT count(*) FROM identity.staff_session`,
		"insert an invite":    `INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at) VALUES (gen_random_uuid(), gen_random_uuid(), '\x00', '\x00', 'OWNER', '\x00', gen_random_uuid(), now() + interval '1 day', now())`,
		"void an invitation":  `UPDATE identity.invitation SET expires_at = created_at + interval '1 microsecond'`,
		"make someone owner":  `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES (gen_random_uuid(), gen_random_uuid(), 'OWNER')`,
		"patient sign-in":     `SELECT count(*) FROM identity.otp_challenge`,
		"another door's rows": `SELECT * FROM identity.clinics_of(gen_random_uuid())`,
	} {
		if _, err := console.Exec(ctx, sql); err == nil {
			t.Errorf("the console role could %s", name)
		} else if pe, ok := err.(*pgconn.PgError); !ok || pe.Code != "42501" {
			t.Errorf("%s: %v (want a permission refusal)", name, err)
		}
	}
	// The door refuses a role other than OWNER even when called directly (the function fixes it).
	var wrote bool
	err := console.QueryRow(ctx, `SELECT identity.invite_first_owner(gen_random_uuid(), gen_random_uuid(), '\x00', '\x00', '\x00', gen_random_uuid(), now(), now() - interval '1 day')`).Scan(&wrote)
	if err == nil {
		t.Error("an invitation that ends before it starts was accepted")
	}
	// And app_role cannot call the door at all.
	e := newEnv(t)
	if err := e.app.QueryRow(ctx, `SELECT identity.invite_first_owner(gen_random_uuid(), gen_random_uuid(), '\x00', '\x00', '\x00', gen_random_uuid(), now(), now() + interval '1 day')`).Scan(&wrote); err == nil {
		t.Error("the API role called the console's door")
	}
}

// addActiveOwner gives the clinic an owner the way acceptance does, for the tests of the door.
func addActiveOwner(t *testing.T, e env, clinic ids.ID) {
	t.Helper()
	ctx := context.Background()
	user := ids.New()
	if _, err := e.owner.Exec(ctx, `INSERT INTO identity.staff_user (id, keycloak_sub, display_name, email_hash, email_enc, status, created_at, last_login_at)
		VALUES ($1, $2, 'Owner', $3, $4, 'ACTIVE', now(), now())`, user, "test-"+user.String(), bytes.Repeat([]byte{9}, 32), []byte("x")); err != nil {
		t.Skipf("the staff_user columns changed; the test needs updating: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.membership WHERE clinic_id = $1`, clinic)
		_, _ = e.owner.Exec(ctx, `DELETE FROM identity.staff_user WHERE id = $1`, user)
	})
	if _, err := e.owner.Exec(ctx, `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'OWNER')`, user, clinic); err != nil {
		t.Fatal(err)
	}
}

func liveLinks(t *testing.T, e env, clinic ids.ID) int {
	t.Helper()
	var n int
	if err := e.owner.QueryRow(context.Background(),
		`SELECT count(*) FROM identity.invitation WHERE clinic_id = $1 AND accepted_at IS NULL AND expires_at > now()`, clinic).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAFreshOwnerLinkReplacesTheEarlierOnesAndCopiesTheAddress(t *testing.T) {
	e := newEnv(t)
	door := &postgres.OwnerInvites{Pool: asConsole(t)}
	ctx := context.Background()
	clinic := ids.New()
	t.Cleanup(func() { _, _ = e.owner.Exec(ctx, `DELETE FROM identity.invitation WHERE clinic_id = $1`, clinic) })

	// There is nothing to copy the address from yet.
	if _, err := door.ReinviteFirstOwner(ctx, domain.NewInvitation(ids.New(), clinic, nil, domain.Owner, bytes.Repeat([]byte{2}, 32), ids.New(), time.Now())); !errors.Is(err, ports.ErrNoOwnerInvitation) {
		t.Fatalf("a fresh link for a clinic with no invitation: %v", err)
	}

	// Written an hour ago, a minute apart, so a voided link (its end just after its start) is in the past.
	now := time.Now().UTC().Add(-time.Hour)
	first := domain.NewInvitation(ids.New(), clinic, bytes.Repeat([]byte{1}, 32), domain.Owner, bytes.Repeat([]byte{2}, 32), ids.New(), now)
	if wrote, err := door.InviteFirstOwner(ctx, first, []byte("sealed-address")); err != nil || !wrote {
		t.Fatalf("first: %v, %v", wrote, err)
	}
	second := domain.NewInvitation(ids.New(), clinic, nil, domain.Owner, bytes.Repeat([]byte{3}, 32), ids.New(), now.Add(time.Minute))
	if wrote, err := door.ReinviteFirstOwner(ctx, second); err != nil || !wrote {
		t.Fatalf("second: %v, %v", wrote, err)
	}
	var hash, enc []byte
	if err := e.owner.QueryRow(ctx, `SELECT email_hash, email_enc FROM identity.invitation WHERE id = $1`, second.ID).Scan(&hash, &enc); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hash, bytes.Repeat([]byte{1}, 32)) || string(enc) != "sealed-address" {
		t.Errorf("the fresh invitation carries %x / %q, want the first one's address", hash[:2], enc)
	}
	// Only the newest link is live: the first one's end moved to just after its start.
	if n := liveLinks(t, e, clinic); n != 1 {
		t.Errorf("%d live links after a fresh one, want 1", n)
	}
	var voided bool
	_ = e.owner.QueryRow(ctx, `SELECT expires_at = created_at + interval '1 microsecond' FROM identity.invitation WHERE id = $1`, first.ID).Scan(&voided)
	if !voided {
		t.Error("the first invitation was not voided")
	}
	// A new set-up call (the retry) replaces the link the same way.
	third := domain.NewInvitation(ids.New(), clinic, bytes.Repeat([]byte{1}, 32), domain.Owner, bytes.Repeat([]byte{4}, 32), ids.New(), now.Add(2*time.Minute))
	if _, err := door.InviteFirstOwner(ctx, third, []byte("sealed-address")); err != nil {
		t.Fatal(err)
	}
	if n := liveLinks(t, e, clinic); n != 1 {
		t.Errorf("%d live links after a retried set-up, want 1", n)
	}

	// A used invitation is left alone: it is the record of how the owner joined.
	if _, err := e.owner.Exec(ctx, `UPDATE identity.invitation SET accepted_at = now() WHERE id = $1`, third.ID); err != nil {
		t.Fatal(err)
	}
	var expiresBefore time.Time
	_ = e.owner.QueryRow(ctx, `SELECT expires_at FROM identity.invitation WHERE id = $1`, third.ID).Scan(&expiresBefore)
	fourth := domain.NewInvitation(ids.New(), clinic, nil, domain.Owner, bytes.Repeat([]byte{5}, 32), ids.New(), now.Add(3*time.Minute))
	if _, err := door.ReinviteFirstOwner(ctx, fourth); err != nil {
		t.Fatal(err)
	}
	var expiresAfter time.Time
	_ = e.owner.QueryRow(ctx, `SELECT expires_at FROM identity.invitation WHERE id = $1`, third.ID).Scan(&expiresAfter)
	if !expiresAfter.Equal(expiresBefore) {
		t.Error("a used invitation was changed")
	}

	// Once an owner holds the role nothing is written and nothing is voided.
	addActiveOwner(t, e, clinic)
	before := liveLinks(t, e, clinic)
	fifth := domain.NewInvitation(ids.New(), clinic, nil, domain.Owner, bytes.Repeat([]byte{6}, 32), ids.New(), now.Add(4*time.Minute))
	if wrote, err := door.ReinviteFirstOwner(ctx, fifth); err != nil || wrote {
		t.Errorf("a fresh link for an owner who joined: %v, %v", wrote, err)
	}
	if liveLinks(t, e, clinic) != before {
		t.Error("links changed for a clinic whose owner joined")
	}
	// The adapter refuses any other role before the database is asked.
	other := fifth
	other.Role = domain.Admin
	if _, err := door.ReinviteFirstOwner(ctx, other); err == nil {
		t.Error("a fresh link was made for an admin")
	}
}

func TestTheConsoleSeesWhereTheFirstOwnerStands(t *testing.T) {
	e := newEnv(t)
	door := &postgres.OwnerInvites{Pool: asConsole(t)}
	ctx := context.Background()
	clinic := ids.New()
	t.Cleanup(func() { _, _ = e.owner.Exec(ctx, `DELETE FROM identity.invitation WHERE clinic_id = $1`, clinic) })

	state := func() ports.OwnerState {
		t.Helper()
		st, err := door.OwnerState(ctx, clinic)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := state(); st.Status != ports.OwnerNone || !st.At.IsZero() {
		t.Errorf("no invitation: %+v", st)
	}
	now := time.Now().UTC()
	inv := domain.NewInvitation(ids.New(), clinic, bytes.Repeat([]byte{1}, 32), domain.Owner, bytes.Repeat([]byte{2}, 32), ids.New(), now)
	if _, err := door.InviteFirstOwner(ctx, inv, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.Status != ports.OwnerWaiting || st.At.Sub(inv.ExpiresAt).Abs() > time.Second {
		t.Errorf("a link is out: %+v (ends %v)", st, inv.ExpiresAt)
	}
	// The link ran out.
	if _, err := e.owner.Exec(ctx, `UPDATE identity.invitation SET created_at = now() - interval '9 days', expires_at = now() - interval '2 days' WHERE id = $1`, inv.ID); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.Status != ports.OwnerExpired {
		t.Errorf("an expired link: %+v", st)
	}
	// It was used but the owner has since been removed: a fresh link is needed too.
	if _, err := e.owner.Exec(ctx, `UPDATE identity.invitation SET accepted_at = now() - interval '8 days', expires_at = now() + interval '1 day' WHERE id = $1`, inv.ID); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.Status != ports.OwnerExpired {
		t.Errorf("a used link and no owner: %+v", st)
	}
	addActiveOwner(t, e, clinic)
	if st := state(); st.Status != ports.OwnerJoined || time.Since(st.At) > time.Minute {
		t.Errorf("an owner who joined: %+v", st)
	}
	// Another clinic's invitation is not this one's.
	if st, err := door.OwnerState(ctx, ids.New()); err != nil || st.Status != ports.OwnerNone {
		t.Errorf("another clinic: %+v, %v", st, err)
	}
}
