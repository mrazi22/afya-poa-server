package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// StaffStore keeps staff, their sessions, memberships and invitations. A transaction for a clinic runs
// inside that clinic's row-level security, so a query that forgets the clinic still sees only its
// rows; a transaction with no clinic sees the tables that belong to people (staff_user, staff_session,
// staff_login) and, through identity.clinics_of, the clinics one person works at.
type StaffStore struct {
	Pool db.Beginner
}

var _ ports.StaffStore = (*StaffStore)(nil)

// InTx implements ports.StaffStore.
func (s *StaffStore) InTx(ctx context.Context, clinic ids.ID, fn func(ports.StaffTx) error) error {
	if clinic.IsZero() {
		return db.InTx(ctx, s.Pool, func(tx pgx.Tx) error { return fn(&staffTx{tx: tx}) })
	}
	return tenant.InTx(tenant.With(ctx, clinic), s.Pool, func(tx pgx.Tx) error {
		return fn(&staffTx{tx: tx, clinic: clinic})
	})
}

type staffTx struct {
	tx     pgx.Tx
	clinic ids.ID
}

func (t *staffTx) DB() db.DBTX { return t.tx }

var errNeedsClinic = errors.New("identity: this call needs a transaction with a clinic")

func (t *staffTx) need() error {
	if t.clinic.IsZero() {
		return errNeedsClinic
	}
	return nil
}

func (t *staffTx) InsertLogin(ctx context.Context, l domain.StaffLogin) error {
	var returnTo any
	if l.ReturnTo != "" {
		returnTo = l.ReturnTo
	}
	_, err := t.tx.Exec(ctx, `
		INSERT INTO identity.staff_login (id, state_hash, nonce, code_verifier, return_to, invite_clinic, invitation_id, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		l.ID, l.StateHash, l.Nonce, l.Verifier, returnTo, nullID(l.InviteClinic), nullID(l.InvitationID), l.CreatedAt, l.ExpiresAt)
	return err
}

func (t *staffTx) TakeLogin(ctx context.Context, stateHash []byte, now time.Time) (domain.StaffLogin, bool, error) {
	var l domain.StaffLogin
	var returnTo *string
	var clinic, inv *ids.ID
	err := t.tx.QueryRow(ctx, `
		DELETE FROM identity.staff_login WHERE state_hash = $1
		RETURNING id, state_hash, nonce, code_verifier, return_to, invite_clinic, invitation_id, created_at, expires_at`, stateHash).
		Scan(&l.ID, &l.StateHash, &l.Nonce, &l.Verifier, &returnTo, &clinic, &inv, &l.CreatedAt, &l.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.StaffLogin{}, false, nil
	}
	if err != nil {
		return domain.StaffLogin{}, false, err
	}
	if returnTo != nil {
		l.ReturnTo = *returnTo
	}
	l.InviteClinic, l.InvitationID = idOf(clinic), idOf(inv)
	return l, l.Fresh(now), nil
}

const staffUserColumns = `id, keycloak_sub, display_name, status, last_login_at`

func scanUser(row pgx.Row) (domain.StaffUser, error) {
	var u domain.StaffUser
	var status string
	var last *time.Time
	if err := row.Scan(&u.ID, &u.Subject, &u.DisplayName, &status, &last); err != nil {
		return domain.StaffUser{}, err
	}
	u.Status, u.LastLoginAt = domain.StaffStatus(status), timeOf(last)
	return u, nil
}

func (t *staffTx) UserBySubject(ctx context.Context, subject string) (domain.StaffUser, bool, error) {
	u, err := scanUser(t.tx.QueryRow(ctx, `SELECT `+staffUserColumns+` FROM identity.staff_user WHERE keycloak_sub = $1`, subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.StaffUser{}, false, nil
	}
	return u, err == nil, err
}

func (t *staffTx) UserByID(ctx context.Context, id ids.ID) (domain.StaffUser, bool, error) {
	u, err := scanUser(t.tx.QueryRow(ctx, `SELECT `+staffUserColumns+` FROM identity.staff_user WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.StaffUser{}, false, nil
	}
	return u, err == nil, err
}

// SaveUser inserts the person or updates the one with this id. A nil hash or sealed address keeps
// the stored one, so changing only the status does not need the address.
func (t *staffTx) SaveUser(ctx context.Context, u domain.StaffUser, emailHash, emailSealed []byte) error {
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.staff_user
		   SET display_name = $2, status = $3, last_login_at = $4,
		       email_hash = coalesce($5, email_hash), email_enc = coalesce($6, email_enc)
		 WHERE id = $1`, u.ID, u.DisplayName, string(u.Status), nullTime(u.LastLoginAt), emailHash, emailSealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	_, err = t.tx.Exec(ctx, `
		INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status, last_login_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		u.ID, u.Subject, emailHash, emailSealed, u.DisplayName, string(u.Status), nullTime(u.LastLoginAt))
	return err
}

func (t *staffTx) InsertSession(ctx context.Context, s domain.StaffSession) error {
	_, err := t.tx.Exec(ctx, `
		INSERT INTO identity.staff_session (id, token_hash, user_id, active_clinic_id, created_at, last_seen_at, expires_at, authenticated_at, mfa)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		s.ID, s.TokenHash, s.UserID, nullID(s.ActiveClinic), s.CreatedAt, s.LastSeenAt, s.ExpiresAt, s.AuthenticatedAt, s.MFA)
	return err
}

func (t *staffTx) SessionByToken(ctx context.Context, tokenHash []byte) (domain.StaffSession, bool, error) {
	var s domain.StaffSession
	var clinic *ids.ID
	var revoked *time.Time
	err := t.tx.QueryRow(ctx, `
		SELECT id, user_id, token_hash, active_clinic_id, created_at, last_seen_at, expires_at, authenticated_at, mfa, revoked_at
		  FROM identity.staff_session WHERE token_hash = $1`, tokenHash).
		Scan(&s.ID, &s.UserID, &s.TokenHash, &clinic, &s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt, &s.AuthenticatedAt, &s.MFA, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.StaffSession{}, false, nil
	}
	if err != nil {
		return domain.StaffSession{}, false, err
	}
	s.ActiveClinic, s.Ended = idOf(clinic), revoked != nil
	return s, true, nil
}

// TouchSession moves last_seen_at forward, never back, and never on a session that is over.
func (t *staffTx) TouchSession(ctx context.Context, id ids.ID, at time.Time) error {
	_, err := t.tx.Exec(ctx, `
		UPDATE identity.staff_session SET last_seen_at = $2
		 WHERE id = $1 AND revoked_at IS NULL AND last_seen_at < $2`, id, at)
	return err
}

func (t *staffTx) ChooseClinic(ctx context.Context, id, clinic ids.ID) error {
	_, err := t.tx.Exec(ctx, `UPDATE identity.staff_session SET active_clinic_id = $2 WHERE id = $1 AND revoked_at IS NULL`, id, clinic)
	return err
}

func (t *staffTx) EndSession(ctx context.Context, id ids.ID, at time.Time, why domain.StaffEnd) (bool, error) {
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.staff_session SET revoked_at = $2, revoked_reason = $3
		 WHERE id = $1 AND revoked_at IS NULL`, id, at, string(why))
	return tag.RowsAffected() == 1, err
}

func (t *staffTx) EndUserSessions(ctx context.Context, user, clinic ids.ID, at time.Time, why domain.StaffEnd) (int, error) {
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.staff_session SET revoked_at = $3, revoked_reason = $4
		 WHERE user_id = $1 AND revoked_at IS NULL AND ($2::uuid IS NULL OR active_clinic_id = $2)`,
		user, nullID(clinic), at, string(why))
	return int(tag.RowsAffected()), err
}

func (t *staffTx) ClinicsOf(ctx context.Context, user ids.ID) ([]domain.ClinicRoles, error) {
	rows, err := t.tx.Query(ctx, `SELECT clinic_id, role FROM identity.clinics_of($1)`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ClinicRoles
	for rows.Next() {
		var clinic ids.ID
		var role string
		if err := rows.Scan(&clinic, &role); err != nil {
			return nil, err
		}
		r := domain.Role(strings.ToLower(role))
		if n := len(out); n > 0 && out[n-1].Clinic == clinic {
			out[n-1].Roles = append(out[n-1].Roles, r)
		} else {
			out = append(out, domain.ClinicRoles{Clinic: clinic, Roles: []domain.Role{r}})
		}
	}
	for i := range out {
		slices.Sort(out[i].Roles)
	}
	return out, rows.Err()
}

func (t *staffTx) MembershipOf(ctx context.Context, user ids.ID) (domain.Membership, bool, error) {
	if err := t.need(); err != nil {
		return domain.Membership{}, false, err
	}
	rows, err := t.tx.Query(ctx, `
		SELECT role, clinical_access, clinic_wide_clinical
		  FROM identity.membership WHERE user_id = $1 AND revoked_at IS NULL ORDER BY role`, user)
	if err != nil {
		return domain.Membership{}, false, err
	}
	defer rows.Close()
	m := domain.Membership{User: user}
	for rows.Next() {
		var role string
		var nurse, doctor bool
		if err := rows.Scan(&role, &nurse, &doctor); err != nil {
			return domain.Membership{}, false, err
		}
		m.Roles = append(m.Roles, domain.Role(strings.ToLower(role)))
		m.ClinicalAccess = m.ClinicalAccess || nurse
		m.ClinicWideClinical = m.ClinicWideClinical || doctor
	}
	if err := rows.Err(); err != nil {
		return domain.Membership{}, false, err
	}
	slices.Sort(m.Roles)
	return m, len(m.Roles) > 0, nil
}

func (t *staffTx) Members(ctx context.Context) ([]ports.MemberRow, error) {
	if err := t.need(); err != nil {
		return nil, err
	}
	rows, err := t.tx.Query(ctx, `
		SELECT u.id, u.keycloak_sub, u.display_name, u.status, u.last_login_at, u.email_enc,
		       m.role, m.clinical_access, m.clinic_wide_clinical
		  FROM identity.membership m
		  JOIN identity.staff_user u ON u.id = m.user_id
		 WHERE m.revoked_at IS NULL
		 ORDER BY u.id, m.role`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ports.MemberRow
	for rows.Next() {
		var u domain.StaffUser
		var status, role string
		var last *time.Time
		var sealed []byte
		var nurse, doctor bool
		if err := rows.Scan(&u.ID, &u.Subject, &u.DisplayName, &status, &last, &sealed, &role, &nurse, &doctor); err != nil {
			return nil, err
		}
		u.Status, u.LastLoginAt = domain.StaffStatus(status), timeOf(last)
		if n := len(out); n == 0 || out[n-1].User.ID != u.ID {
			out = append(out, ports.MemberRow{User: u, Membership: domain.Membership{User: u.ID}, EmailSealed: sealed})
		}
		m := &out[len(out)-1].Membership
		m.Roles = append(m.Roles, domain.Role(strings.ToLower(role)))
		m.ClinicalAccess = m.ClinicalAccess || nurse
		m.ClinicWideClinical = m.ClinicWideClinical || doctor
	}
	for i := range out {
		slices.Sort(out[i].Membership.Roles)
	}
	return out, rows.Err()
}

func (t *staffTx) ActiveOwners(ctx context.Context) ([]ids.ID, error) {
	if err := t.need(); err != nil {
		return nil, err
	}
	rows, err := t.tx.Query(ctx, `
		SELECT user_id FROM identity.membership
		 WHERE role = 'OWNER' AND revoked_at IS NULL
		 ORDER BY user_id FOR UPDATE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ids.ID
	for rows.Next() {
		var id ids.ID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (t *staffTx) PutMembership(ctx context.Context, m domain.Membership, by ids.ID, at time.Time) error {
	if err := t.need(); err != nil {
		return err
	}
	if err := (domain.RoleChange{Roles: m.Roles, ClinicalAccess: m.ClinicalAccess, ClinicWideClinical: m.ClinicWideClinical}).Validate(); err != nil {
		return err
	}
	upper := make([]string, 0, len(m.Roles))
	for _, r := range m.Roles {
		role := strings.ToUpper(string(r))
		upper = append(upper, role)
		// A role that was already held keeps who granted it and when; one that comes back is a new grant.
		_, err := t.tx.Exec(ctx, `
			INSERT INTO identity.membership (user_id, clinic_id, role, clinical_access, clinic_wide_clinical, granted_by, granted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (user_id, clinic_id, role) DO UPDATE SET
				clinical_access      = EXCLUDED.clinical_access,
				clinic_wide_clinical = EXCLUDED.clinic_wide_clinical,
				granted_by = CASE WHEN identity.membership.revoked_at IS NULL THEN identity.membership.granted_by ELSE EXCLUDED.granted_by END,
				granted_at = CASE WHEN identity.membership.revoked_at IS NULL THEN identity.membership.granted_at ELSE EXCLUDED.granted_at END,
				revoked_at = NULL`,
			m.User, t.clinic, role, m.ClinicalAccess && r == domain.Nurse, m.ClinicWideClinical && r == domain.Doctor, nullID(by), at)
		if err != nil {
			return fmt.Errorf("identity: grant a role: %w", err)
		}
	}
	_, err := t.tx.Exec(ctx, `
		UPDATE identity.membership SET revoked_at = $3
		 WHERE user_id = $1 AND clinic_id = $2 AND revoked_at IS NULL AND NOT (role = ANY($4))`,
		m.User, t.clinic, at, upper)
	return err
}

func (t *staffTx) InsertInvitation(ctx context.Context, i domain.Invitation, emailSealed []byte) error {
	if err := t.need(); err != nil {
		return err
	}
	_, err := t.tx.Exec(ctx, `
		INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		i.ID, i.Clinic, i.EmailHash, emailSealed, strings.ToUpper(string(i.Role)), i.TokenHash, i.InvitedBy, i.ExpiresAt, i.CreatedAt)
	return err
}

const invitationColumns = `id, clinic_id, email_hash, role, token_hash, invited_by, created_at, expires_at, accepted_at`

func scanInvitation(row pgx.Row) (domain.Invitation, error) {
	var i domain.Invitation
	var role string
	var accepted *time.Time
	if err := row.Scan(&i.ID, &i.Clinic, &i.EmailHash, &role, &i.TokenHash, &i.InvitedBy, &i.CreatedAt, &i.ExpiresAt, &accepted); err != nil {
		return domain.Invitation{}, err
	}
	i.Role, i.AcceptedAt = domain.Role(strings.ToLower(role)), timeOf(accepted)
	return i, nil
}

func (t *staffTx) oneInvitation(ctx context.Context, where string, args ...any) (domain.Invitation, bool, error) {
	if err := t.need(); err != nil {
		return domain.Invitation{}, false, err
	}
	i, err := scanInvitation(t.tx.QueryRow(ctx, `SELECT `+invitationColumns+` FROM identity.invitation WHERE `+where+` ORDER BY created_at DESC LIMIT 1`, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Invitation{}, false, nil
	}
	return i, err == nil, err
}

func (t *staffTx) InvitationByID(ctx context.Context, id ids.ID) (domain.Invitation, bool, error) {
	return t.oneInvitation(ctx, `id = $1`, id)
}

func (t *staffTx) InvitationByTokenHash(ctx context.Context, tokenHash []byte) (domain.Invitation, bool, error) {
	return t.oneInvitation(ctx, `token_hash = $1`, tokenHash)
}

func (t *staffTx) OpenInvitationFor(ctx context.Context, emailHash []byte, role domain.Role, now time.Time) (domain.Invitation, bool, error) {
	return t.oneInvitation(ctx, `email_hash = $1 AND role = $2 AND accepted_at IS NULL AND expires_at > $3`, emailHash, strings.ToUpper(string(role)), now)
}

// AcceptInvitation is one conditional update, so of two people who race for one link exactly one
// updates a row.
func (t *staffTx) AcceptInvitation(ctx context.Context, id ids.ID, at time.Time) (bool, error) {
	if err := t.need(); err != nil {
		return false, err
	}
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.invitation SET accepted_at = $2
		 WHERE id = $1 AND accepted_at IS NULL AND expires_at > $2`, id, at)
	return tag.RowsAffected() == 1, err
}
