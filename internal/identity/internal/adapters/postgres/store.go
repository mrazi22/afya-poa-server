package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// Store keeps phone codes and patient sessions in Identity's tables. Every transaction runs inside
// the clinic's row-level security (tenant.InTx), so a query that forgets its clinic still sees
// only that clinic's rows.
type Store struct {
	Pool db.Beginner
}

var _ ports.Store = (*Store)(nil)

// ErrNoClinic is returned for a transaction asked for with no clinic.
var ErrNoClinic = errors.New("identity: a transaction needs a clinic")

// InTx implements ports.Store.
func (s *Store) InTx(ctx context.Context, clinic ids.ID, fn func(ports.Tx) error) error {
	if clinic.IsZero() {
		return ErrNoClinic
	}
	return tenant.InTx(tenant.With(ctx, clinic), s.Pool, func(tx pgx.Tx) error {
		return fn(&tx_{tx: tx})
	})
}

// tx_ is one transaction. The trailing underscore keeps the name clear of the pgx.Tx it wraps.
type tx_ struct{ tx pgx.Tx }

func (t *tx_) DB() db.DBTX { return t.tx }

// nullID is the argument for a nullable uuid column: NULL for the zero id.
func nullID(id ids.ID) any {
	if id.IsZero() {
		return nil
	}
	return id
}

// nullTime is the argument for a nullable timestamp column: NULL for the zero time.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func idOf(p *ids.ID) ids.ID {
	if p == nil {
		return ids.ID{}
	}
	return *p
}

func timeOf(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

func (t *tx_) InsertChallenge(ctx context.Context, c domain.Challenge) error {
	var returnTo any
	if c.ReturnTo != "" {
		returnTo = string(c.ReturnTo)
	}
	_, err := t.tx.Exec(ctx, `
		INSERT INTO identity.otp_challenge
		       (id, clinic_id, phone_hash, code_hash, return_to, ip_hash, attempts, max_attempts, created_at, expires_at, consumed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		c.ID, c.Clinic, c.PhoneHash, c.CodeHash, returnTo, c.IPHash, c.Attempts, c.MaxAttempts, c.CreatedAt, c.ExpiresAt, nullTime(c.ConsumedAt))
	if err != nil {
		return fmt.Errorf("identity: insert a code: %w", err)
	}
	return nil
}

func (t *tx_) LatestChallenge(ctx context.Context, phoneHash []byte) (domain.Challenge, bool, error) {
	var (
		c        domain.Challenge
		returnTo *string
		consumed *time.Time
	)
	err := t.tx.QueryRow(ctx, `
		SELECT id, clinic_id, phone_hash, code_hash, return_to, ip_hash, attempts, max_attempts, created_at, expires_at, consumed_at
		  FROM identity.otp_challenge
		 WHERE phone_hash = $1
		 ORDER BY created_at DESC, id DESC
		 LIMIT 1
		   FOR UPDATE`, phoneHash).
		Scan(&c.ID, &c.Clinic, &c.PhoneHash, &c.CodeHash, &returnTo, &c.IPHash, &c.Attempts, &c.MaxAttempts, &c.CreatedAt, &c.ExpiresAt, &consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Challenge{}, false, nil
	}
	if err != nil {
		return domain.Challenge{}, false, fmt.Errorf("identity: read the latest code: %w", err)
	}
	if returnTo != nil {
		c.ReturnTo = domain.ReturnTo(*returnTo)
	}
	c.ConsumedAt = timeOf(consumed)
	return c, true, nil
}

func (t *tx_) SaveChallenge(ctx context.Context, c domain.Challenge) error {
	tag, err := t.tx.Exec(ctx, `UPDATE identity.otp_challenge SET attempts = $2, consumed_at = $3 WHERE id = $1`,
		c.ID, c.Attempts, nullTime(c.ConsumedAt))
	if err != nil {
		return fmt.Errorf("identity: save a code: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("identity: save a code: %d rows changed, want 1", tag.RowsAffected())
	}
	return nil
}

func (t *tx_) InsertSession(ctx context.Context, s domain.Session) error {
	_, err := t.tx.Exec(ctx, `
		INSERT INTO identity.patient_session
		       (id, clinic_id, token_hash, state, phone_hash, phone_enc, patient_id, via_link_id, created_at, last_seen_at, expires_at, ua_hash, ip_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		s.ID, s.Clinic, s.TokenHash, string(s.State), s.PhoneHash, s.PhoneEnc, nullID(s.Patient), nullID(s.ViaLink),
		s.CreatedAt, s.LastSeenAt, s.ExpiresAt, s.UAHash, s.IPHash)
	if err != nil {
		return fmt.Errorf("identity: insert a session: %w", err)
	}
	return nil
}

const sessionColumns = `id, clinic_id, token_hash, state, phone_hash, phone_enc, patient_id, via_link_id,
	created_at, last_seen_at, expires_at, ended_at, end_reason, ua_hash, ip_hash`

func scanSession(row pgx.Row) (domain.Session, bool, error) {
	var (
		s            domain.Session
		state        string
		patient, via *ids.ID
		endedAt      *time.Time
		endReason    *string
	)
	err := row.Scan(&s.ID, &s.Clinic, &s.TokenHash, &state, &s.PhoneHash, &s.PhoneEnc, &patient, &via,
		&s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt, &endedAt, &endReason, &s.UAHash, &s.IPHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Session{}, false, nil
	}
	if err != nil {
		return domain.Session{}, false, fmt.Errorf("identity: read a session: %w", err)
	}
	s.State = domain.SessionState(state)
	s.Patient, s.ViaLink, s.EndedAt = idOf(patient), idOf(via), timeOf(endedAt)
	if endReason != nil {
		s.EndReason = domain.EndReason(*endReason)
	}
	return s, true, nil
}

func (t *tx_) SessionByToken(ctx context.Context, tokenHash []byte) (domain.Session, bool, error) {
	return scanSession(t.tx.QueryRow(ctx, `SELECT `+sessionColumns+` FROM identity.patient_session WHERE token_hash = $1`, tokenHash))
}

func (t *tx_) SessionByID(ctx context.Context, id ids.ID) (domain.Session, bool, error) {
	return scanSession(t.tx.QueryRow(ctx, `SELECT `+sessionColumns+` FROM identity.patient_session WHERE id = $1`, id))
}

// TouchSession moves the last activity forward and never back, so a request carrying an earlier
// clock reading than one that finished first cannot shorten a session.
func (t *tx_) TouchSession(ctx context.Context, id ids.ID, at time.Time) error {
	_, err := t.tx.Exec(ctx, `
		UPDATE identity.patient_session SET last_seen_at = GREATEST(last_seen_at, $2)
		 WHERE id = $1 AND state <> 'ENDED'`, id, at)
	if err != nil {
		return fmt.Errorf("identity: touch a session: %w", err)
	}
	return nil
}

func (t *tx_) EndSession(ctx context.Context, id ids.ID, at time.Time, why domain.EndReason) (bool, error) {
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.patient_session SET state = 'ENDED', ended_at = $2, end_reason = $3
		 WHERE id = $1 AND state <> 'ENDED'`, id, at, string(why))
	if err != nil {
		return false, fmt.Errorf("identity: end a session: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (t *tx_) BindSession(ctx context.Context, id, patient ids.ID) (bool, error) {
	tag, err := t.tx.Exec(ctx, `
		UPDATE identity.patient_session SET state = 'BOUND', patient_id = $2
		 WHERE id = $1 AND state <> 'ENDED' AND (patient_id IS NULL OR patient_id = $2)`, id, patient)
	if err != nil {
		return false, fmt.Errorf("identity: bind a session: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (t *tx_) EndPatientSessions(ctx context.Context, patient ids.ID, at time.Time, why domain.EndReason) ([]ids.ID, error) {
	rows, err := t.tx.Query(ctx, `
		UPDATE identity.patient_session SET state = 'ENDED', ended_at = $2, end_reason = $3
		 WHERE patient_id = $1 AND state <> 'ENDED'
		RETURNING id`, patient, at, string(why))
	if err != nil {
		return nil, fmt.Errorf("identity: end a patient's sessions: %w", err)
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[ids.ID])
	if err != nil {
		return nil, fmt.Errorf("identity: end a patient's sessions: %w", err)
	}
	return ended, nil
}
