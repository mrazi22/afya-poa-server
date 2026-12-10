package wiring_test

import (
	"context"
	"crypto/rand"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// leakSeeds gives the generated cross-clinic test one valid row for each clinic table, keyed
// "schema.table". A module adds an entry in the same change that adds its table, for example
//
//	"payments.payment": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
//		_, err := tx.Exec(ctx, `INSERT INTO payments.payment (id, clinic_id, ...) VALUES ($1, $2, ...)`, ids.New(), clinic, ...)
//		return err
//	},
//
// The function runs as the database owner, so it may insert parent rows first. A clinic table
// without an entry fails TestEveryClinicTableHasALeakTest.
var leakSeeds = map[string]testkit.LeakSeed{
	// The suite rolls the seed back with everything else it does, so the trail keeps nothing.
	"audit.entry": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			VALUES ($1, 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', $2, 'CLINICAL')`,
			clinic, ids.New())
		return err
	},

	"identity.membership": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		user, err := seedStaffUser(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'DOCTOR')`, user, clinic)
		return err
	},
	"identity.invitation": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at)
			VALUES ($1, $2, $3, '\x00', 'NURSE', $4, $5, now() + interval '7 days')`,
			ids.New(), clinic, seedHash(), seedHash(), ids.New())
		return err
	},
	"identity.otp_challenge": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, expires_at)
			VALUES ($1, $2, $3, '\x00', $4, now() + interval '10 minutes')`,
			ids.New(), clinic, seedHash(), seedHash())
		return err
	},
	"identity.patient_session": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at)
			VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', now() + interval '2 hours')`,
			ids.New(), clinic, seedHash(), seedHash())
		return err
	},
	"identity.support_grant": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at)
			VALUES ($1, $2, 'support-1', 'METADATA', 'checking a failed booking', $3, now(), now() + interval '2 hours')`,
			ids.New(), clinic, ids.New())
		return err
	},
}

// seedStaffUser inserts a staff member for a membership to refer to. The row has no clinic, so the
// suite's rollback is what removes it.
func seedStaffUser(ctx context.Context, tx pgx.Tx) (ids.ID, error) {
	id := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status)
		VALUES ($1, $2, $3, '\x00', 'Seed User', 'ACTIVE')`,
		id, "seed-"+id.String(), seedHash())
	return id, err
}

// seedHash is 32 bytes of random: the stand-in for a keyed hash, which the database only checks
// for length.
func seedHash() []byte {
	h := make([]byte, 32)
	_, _ = rand.Read(h)
	return h
}
