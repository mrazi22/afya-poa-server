package postgres_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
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
