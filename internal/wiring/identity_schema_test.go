package wiring_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// These tests are about the identity schema itself: what the database refuses whoever writes, and
// what each login role may touch. They run as the database owner and switch to app_role or
// console_role the way the real logins would. The use cases' tests are in internal/identity.

const uniqueViolation = "23505"

// h32 is a 32-byte value of the length a keyed hash has.
func h32() []byte { return seedHash() }

// seedUser inserts a staff user and returns its id.
func seedUser(t *testing.T, ctx context.Context, tx pgx.Tx) ids.ID {
	t.Helper()
	id, err := seedStaffUser(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTheIdentitySchemaRefusesRowsThatBreakItsInvariants(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()

	type bad struct {
		name string
		sql  string
		args func(user ids.ID) []any
		code string
	}
	member := func(role, flags string) string {
		return `INSERT INTO identity.membership (user_id, clinic_id, role` + flags + `) VALUES ($1, $2, '` + role + `'`
	}
	cases := []bad{
		// A role the design does not have; a switch on a role it does not belong to. The database
		// is what keeps "admins and reception never obtain clinical content" true.
		{"unknown role", member("SUPERUSER", "") + `)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"the nurse switch on an admin", member("ADMIN", ", clinical_access") + `, true)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"the nurse switch on reception", member("RECEPTION", ", clinical_access") + `, true)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"the nurse switch on an owner", member("OWNER", ", clinical_access") + `, true)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"the clinic-wide switch on a nurse", member("NURSE", ", clinic_wide_clinical") + `, true)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"the clinic-wide switch on an admin", member("ADMIN", ", clinic_wide_clinical") + `, true)`, func(u ids.ID) []any { return []any{u, clinic} }, checkViolation},
		{"a membership of nobody", member("OWNER", "") + `)`, func(ids.ID) []any { return []any{ids.New(), clinic} }, "23503"},

		{"a staff status that does not exist", `INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status) VALUES ($1, $2, $3, '\x00', 'A', 'RETIRED')`,
			func(ids.ID) []any { return []any{ids.New(), "sub-x", h32()} }, checkViolation},
		{"an email hash of the wrong length", `INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status) VALUES ($1, $2, $3, '\x00', 'A', 'ACTIVE')`,
			func(ids.ID) []any { return []any{ids.New(), "sub-y", []byte("short")} }, checkViolation},
		{"a nameless staff member", `INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status) VALUES ($1, $2, $3, '\x00', '', 'ACTIVE')`,
			func(ids.ID) []any { return []any{ids.New(), "sub-z", h32()} }, checkViolation},

		// A phone code: at most 10 minutes and 5 tries, only ever a hash.
		{"a code that lives 16 minutes", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, created_at, expires_at) VALUES ($1, $2, $3, '\x00', $4, now(), now() + interval '16 minutes')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"a code that is already expired", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, created_at, expires_at) VALUES ($1, $2, $3, '\x00', $4, now(), now() - interval '1 minute')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"six tries", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, max_attempts, expires_at) VALUES ($1, $2, $3, '\x00', $4, 6, now() + interval '5 minutes')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"more tries used than allowed", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, attempts, expires_at) VALUES ($1, $2, $3, '\x00', $4, 6, now() + interval '5 minutes')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"a code stored in the clear", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, expires_at) VALUES ($1, $2, $3, '\x00', $4, now() + interval '5 minutes')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), []byte("123456")} }, checkViolation},
		{"a channel that does not exist", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, channel, expires_at) VALUES ($1, $2, $3, '\x00', $4, 'FAX', now() + interval '5 minutes')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},

		// A patient session: unbound has no patient, bound always has one, ended says when.
		{"a phone-verified session that already has a patient", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, patient_id, expires_at) VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', $5, now() + interval '2 hours')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32(), ids.New()} }, checkViolation},
		{"a bound session without a patient", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at) VALUES ($1, $2, $3, 'BOUND', $4, '\x00', now() + interval '2 hours')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"an ended session with no end", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at) VALUES ($1, $2, $3, 'ENDED', $4, '\x00', now() + interval '2 hours')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"a live session that has an end", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, ended_at, expires_at) VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', now(), now() + interval '2 hours')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32()} }, checkViolation},
		{"a cookie stored in the clear", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at) VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', now() + interval '2 hours')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, []byte("a-cookie-value"), h32()} }, checkViolation},

		// A support grant is never longer than four hours and always has a reason.
		{"a grant of four hours and a second", `INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at) VALUES ($1, $2, 's', 'METADATA', 'why', $3, now(), now() + interval '4 hours 1 second')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, ids.New()} }, checkViolation},
		{"a grant that ends before it starts", `INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at) VALUES ($1, $2, 's', 'METADATA', 'why', $3, now(), now() - interval '1 hour')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, ids.New()} }, checkViolation},
		{"a grant with no reason", `INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at) VALUES ($1, $2, 's', 'METADATA', '', $3, now(), now() + interval '1 hour')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, ids.New()} }, checkViolation},
		{"a grant of a scope that does not exist", `INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at) VALUES ($1, $2, 's', 'EVERYTHING', 'why', $3, now(), now() + interval '1 hour')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, ids.New()} }, checkViolation},

		{"an invitation that expired before it was made", `INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at) VALUES ($1, $2, $3, '\x00', 'NURSE', $4, $5, now() - interval '1 day', now())`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32(), ids.New()} }, checkViolation},
		{"an invitation for a role that does not exist", `INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at) VALUES ($1, $2, $3, '\x00', 'KING', $4, $5, now() + interval '7 days')`,
			func(ids.ID) []any { return []any{ids.New(), clinic, h32(), h32(), ids.New()} }, checkViolation},

		{"a verified doctor nobody verified", `INSERT INTO identity.doctor_registration (user_id, kmpdc_number, licence_expiry, status) VALUES ($1, 'A1', '2027-01-01', 'VERIFIED')`,
			func(u ids.ID) []any { return []any{u} }, checkViolation},
		{"a registration status that does not exist", `INSERT INTO identity.doctor_registration (user_id, kmpdc_number, licence_expiry, status) VALUES ($1, 'A2', '2027-01-01', 'APPROVED')`,
			func(u ids.ID) []any { return []any{u} }, checkViolation},

		{"a connection to a provider that is not supported", `INSERT INTO identity.connected_account (user_id, provider, scopes, status, secret_path) VALUES ($1, 'DROPBOX', '{}', 'CONNECTED', 'p')`,
			func(u ids.ID) []any { return []any{u} }, checkViolation},

		{"a counter of a scope that does not exist", `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('guess', $1, now())`,
			func(ids.ID) []any { return []any{h32()} }, checkViolation},
		{"a counter keyed by a raw phone number", `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('otp_phone', $1, now())`,
			func(ids.ID) []any { return []any{[]byte("+254712345678")} }, checkViolation},
	}

	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		user := seedUser(t, ctx, tx)
		for _, c := range cases {
			err := try(ctx, tx, c.sql, c.args(user)...)
			if got := pgCode(err); got != c.code {
				t.Errorf("%s: SQLSTATE %q (%v), want %q", c.name, got, err, c.code)
			}
		}

		// Rows that must be accepted, so the refusals above are not just a broken statement.
		fine := []struct {
			name, sql string
			args      []any
		}{
			{"a solo doctor's three roles", `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'OWNER'), ($1, $2, 'ADMIN'), ($1, $2, 'DOCTOR')`, []any{user, clinic}},
			{"a nurse with the switch", `INSERT INTO identity.membership (user_id, clinic_id, role, clinical_access) VALUES ($1, $2, 'NURSE', true)`, []any{user, clinic}},
			{"a doctor with the clinic-wide switch", `INSERT INTO identity.membership (user_id, clinic_id, role, clinic_wide_clinical) VALUES ($1, $2, 'DOCTOR', true)`, []any{user, clinic}},
			{"a code of ten minutes and five tries", `INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, created_at, expires_at, attempts) VALUES ($1, $2, $3, '\x00', $4, '2026-12-10 08:00:00+00', '2026-12-10 08:10:00+00', 5)`, []any{ids.New(), clinic, h32(), h32()}},
			{"a grant of exactly four hours", `INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at) VALUES ($1, $2, 's', 'CLINICAL', 'a failed booking', $3, '2026-12-10 08:00:00+00', '2026-12-10 12:00:00+00')`, []any{ids.New(), clinic, ids.New()}},
			{"a bound session", `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, patient_id, expires_at) VALUES ($1, $2, $3, 'BOUND', $4, '\x00', $5, now() + interval '2 hours')`, []any{ids.New(), clinic, h32(), h32(), ids.New()}},
			{"a verified doctor somebody verified", `INSERT INTO identity.doctor_registration (user_id, kmpdc_number, licence_expiry, status, verified_by, verified_at) VALUES ($1, 'A3', '2027-01-01', 'VERIFIED', 'operator', now())`, []any{user}},
			{"a counter", `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('otp_phone', $1, now())`, []any{h32()}},
		}
		for _, f := range fine {
			if err := try(ctx, tx, f.sql, f.args...); err != nil {
				t.Errorf("%s was refused: %v", f.name, err)
			}
		}
	})
}

func TestTheSameTokenCannotBeIssuedTwice(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		token := h32()
		session := `INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at) VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', now() + interval '2 hours')`
		if _, err := tx.Exec(ctx, session, ids.New(), clinic, token, h32()); err != nil {
			t.Fatal(err)
		}
		if err := try(ctx, tx, session, ids.New(), clinic, token, h32()); pgCode(err) != uniqueViolation {
			t.Errorf("a second session with the same cookie hash: %v, want a unique violation", err)
		}
		invite := `INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at) VALUES ($1, $2, $3, '\x00', 'NURSE', $4, $5, now() + interval '7 days')`
		if _, err := tx.Exec(ctx, invite, ids.New(), clinic, h32(), token, ids.New()); err != nil {
			t.Fatal(err)
		}
		if err := try(ctx, tx, invite, ids.New(), clinic, h32(), token, ids.New()); pgCode(err) != uniqueViolation {
			t.Errorf("a second invitation with the same token hash: %v, want a unique violation", err)
		}
		reg := `INSERT INTO identity.doctor_registration (user_id, kmpdc_number, licence_expiry) VALUES ($1, 'SAME', '2027-01-01')`
		a, b := seedUser(t, ctx, tx), seedUser(t, ctx, tx)
		if _, err := tx.Exec(ctx, reg, a); err != nil {
			t.Fatal(err)
		}
		if err := try(ctx, tx, reg, b); pgCode(err) != uniqueViolation {
			t.Errorf("two doctors with one KMPDC number: %v, want a unique violation", err)
		}
	})
}

// TestTheLoginRolesTouchIdentityOnlyAsTheDesignSays: the API role reads the clinic tables inside
// its clinic and uses the rate counters, and nothing else yet; the console role has nothing.
func TestTheLoginRolesTouchIdentityOnlyAsTheDesignSays(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic, other := ids.New(), ids.New()

	clinicTables := []string{"membership", "invitation", "otp_challenge", "patient_session", "support_grant"}
	globalTables := []string{"staff_user", "doctor_registration", "connected_account", "rate_event"}

	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		user := seedUser(t, ctx, tx)
		if _, err := tx.Exec(ctx, `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'NURSE'), ($1, $3, 'NURSE')`, user, clinic, other); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('login_ip', $1, now())`, h32()); err != nil {
			t.Fatal(err)
		}

		actAs(t, ctx, tx, "app_role", clinic)

		// The API role reads the clinic tables, and only its own clinic's rows.
		for _, table := range clinicTables {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM identity.`+table).Scan(&n); err != nil {
				t.Errorf("app_role cannot read identity.%s: %v", table, err)
			}
		}
		var mine, theirs int
		_ = tx.QueryRow(ctx, `SELECT count(*) FROM identity.membership`).Scan(&mine)
		_ = tx.QueryRow(ctx, `SELECT count(*) FROM identity.membership WHERE clinic_id = $1`, other).Scan(&theirs)
		if mine != 1 || theirs != 0 {
			t.Errorf("membership rows seen from the clinic: %d, of the other clinic: %d; want 1 and 0", mine, theirs)
		}

		// It writes none of them yet, and holds nothing on the tables that belong to people.
		for _, table := range clinicTables {
			sqls := []string{`INSERT INTO identity.` + table + ` DEFAULT VALUES`, `UPDATE identity.` + table + ` SET clinic_id = clinic_id`, `DELETE FROM identity.` + table}
			if table == "membership" || table == "invitation" {
				// Staff sign-in (S2) adds and updates these; a membership is revoked, never deleted.
				sqls = sqls[2:]
			}
			for _, sql := range sqls {
				if got := pgCode(try(ctx, tx, sql)); got != insufficientPrivilege {
					t.Errorf("app_role: %q gave SQLSTATE %q, want %s (permission denied)", sql, got, insufficientPrivilege)
				}
			}
		}
		for _, table := range []string{"staff_user", "doctor_registration", "connected_account"} {
			sqls := []string{`SELECT 1 FROM identity.` + table, `INSERT INTO identity.` + table + ` DEFAULT VALUES`, `UPDATE identity.` + table + ` SET user_id = user_id`, `DELETE FROM identity.` + table}
			if table == "staff_user" {
				// Staff sign-in (S2) reads, adds and updates the person; nobody deletes one.
				sqls = []string{`DELETE FROM identity.staff_user`}
			}
			for _, sql := range sqls {
				if got := pgCode(try(ctx, tx, sql)); got != insufficientPrivilege {
					t.Errorf("app_role: %q gave SQLSTATE %q, want %s (permission denied)", sql, got, insufficientPrivilege)
				}
			}
		}

		// The rate counters: add, read and prune, never rewrite.
		if err := try(ctx, tx, `INSERT INTO identity.rate_event (scope, key_hash, at) VALUES ('otp_ip', $1, now())`, h32()); err != nil {
			t.Errorf("app_role cannot add a rate event: %v", err)
		}
		if err := try(ctx, tx, `SELECT count(*) FROM identity.rate_event`); err != nil {
			t.Errorf("app_role cannot read the rate events: %v", err)
		}
		if err := try(ctx, tx, `DELETE FROM identity.rate_event WHERE at < now() - interval '2 days'`); err != nil {
			t.Errorf("app_role cannot prune the rate events: %v", err)
		}
		if got := pgCode(try(ctx, tx, `UPDATE identity.rate_event SET at = now()`)); got != insufficientPrivilege {
			t.Errorf("app_role rewrote a rate event: SQLSTATE %q", got)
		}
		for _, table := range append(clinicTables, globalTables...) {
			if got := pgCode(try(ctx, tx, `TRUNCATE identity.`+table)); got != insufficientPrivilege {
				t.Errorf("app_role: TRUNCATE identity.%s gave SQLSTATE %q, want permission denied (TRUNCATE ignores row-level security)", table, got)
			}
		}
	})

	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		actAs(t, ctx, tx, "console_role", clinic)
		for _, table := range append(clinicTables, globalTables...) {
			if got := pgCode(try(ctx, tx, `SELECT count(*) FROM identity.`+table)); got != insufficientPrivilege {
				t.Errorf("console_role read identity.%s: SQLSTATE %q, want permission denied", table, got)
			}
		}
	})
}
