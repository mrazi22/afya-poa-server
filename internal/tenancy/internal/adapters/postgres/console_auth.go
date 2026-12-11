package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ConsoleAuth keeps the console's operators, sign-ins in flight and sessions. Its pool connects as the
// console's role.
type ConsoleAuth struct {
	Pool *pgxpool.Pool
}

var _ ports.ConsoleStore = (*ConsoleAuth)(nil)

// ErrOperatorExists is returned when an operator with the same Keycloak subject is already listed.
var ErrOperatorExists = errors.New("tenancy: that Keycloak account is already an operator")

// InsertLogin implements ports.ConsoleStore.
func (a *ConsoleAuth) InsertLogin(ctx context.Context, l domain.ConsoleLogin) error {
	_, err := a.Pool.Exec(ctx, `INSERT INTO tenancy.console_login (state_hash, nonce, verifier, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)`, l.StateHash, l.Nonce, l.Verifier, l.CreatedAt, l.ExpiresAt)
	if err != nil {
		return fmt.Errorf("tenancy: keep the sign-in: %w", err)
	}
	return nil
}

// TakeLogin implements ports.ConsoleStore. One statement deletes the row and returns it, so two
// browsers using the same state cannot both get it. Expired visits are deleted and not returned.
func (a *ConsoleAuth) TakeLogin(ctx context.Context, stateHash []byte, now time.Time) (domain.ConsoleLogin, bool, error) {
	var l domain.ConsoleLogin
	err := a.Pool.QueryRow(ctx, `DELETE FROM tenancy.console_login WHERE state_hash = $1
		RETURNING state_hash, nonce, verifier, created_at, expires_at`, stateHash).
		Scan(&l.StateHash, &l.Nonce, &l.Verifier, &l.CreatedAt, &l.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ConsoleLogin{}, false, nil
	}
	if err != nil {
		return domain.ConsoleLogin{}, false, fmt.Errorf("tenancy: take the sign-in: %w", err)
	}
	if !now.Before(l.ExpiresAt) {
		return domain.ConsoleLogin{}, false, nil
	}
	return l, true, nil
}

// StartSession implements ports.ConsoleStore.
func (a *ConsoleAuth) StartSession(ctx context.Context, subject, name string, s domain.ConsoleSession, now time.Time,
	record func(ctx context.Context, tx db.DBTX, op domain.Operator) error) (domain.Operator, bool, error) {
	var op domain.Operator
	found := false
	err := db.InTx(ctx, a.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `UPDATE tenancy.operator SET display_name = $2, last_login_at = $3
			WHERE subject = $1 AND status = 'ACTIVE'
			RETURNING operator_id, subject, display_name, status, created_at, last_login_at`, subject, name, now).
			Scan(&op.ID, &op.Subject, &op.DisplayName, &op.Status, &op.CreatedAt, &op.LastLoginAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		s.OperatorID = op.ID
		if _, err := tx.Exec(ctx, `INSERT INTO tenancy.console_session
			(session_id, operator_id, token_hash, auth_time, created_at, last_seen_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			s.ID, s.OperatorID, s.TokenHash, s.AuthTime, s.CreatedAt, s.LastSeenAt, s.ExpiresAt); err != nil {
			return err
		}
		return record(ctx, tx, op)
	})
	if err != nil {
		return domain.Operator{}, false, fmt.Errorf("tenancy: start the console session: %w", err)
	}
	return op, found, nil
}

// Session implements ports.ConsoleStore.
func (a *ConsoleAuth) Session(ctx context.Context, tokenHash []byte) (domain.ConsoleSession, domain.Operator, bool, error) {
	var s domain.ConsoleSession
	var op domain.Operator
	var revoked *time.Time
	var last *time.Time
	err := a.Pool.QueryRow(ctx, `SELECT s.session_id, s.operator_id, s.token_hash, s.auth_time, s.created_at, s.last_seen_at,
			s.expires_at, s.revoked_at, o.subject, o.display_name, o.status, o.created_at, o.last_login_at
		FROM tenancy.console_session s JOIN tenancy.operator o ON o.operator_id = s.operator_id
		WHERE s.token_hash = $1`, tokenHash).
		Scan(&s.ID, &s.OperatorID, &s.TokenHash, &s.AuthTime, &s.CreatedAt, &s.LastSeenAt, &s.ExpiresAt, &revoked,
			&op.Subject, &op.DisplayName, &op.Status, &op.CreatedAt, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ConsoleSession{}, domain.Operator{}, false, nil
	}
	if err != nil {
		return domain.ConsoleSession{}, domain.Operator{}, false, fmt.Errorf("tenancy: read the console session: %w", err)
	}
	if revoked != nil {
		s.RevokedAt = *revoked
	}
	if last != nil {
		op.LastLoginAt = *last
	}
	op.ID = s.OperatorID
	return s, op, true, nil
}

// Touch implements ports.ConsoleStore.
func (a *ConsoleAuth) Touch(ctx context.Context, session ids.ID, now time.Time) error {
	_, err := a.Pool.Exec(ctx, `UPDATE tenancy.console_session SET last_seen_at = $2
		WHERE session_id = $1 AND revoked_at IS NULL AND last_seen_at < $2`, session, now)
	if err != nil {
		return fmt.Errorf("tenancy: touch the console session: %w", err)
	}
	return nil
}

// Revoke implements ports.ConsoleStore.
func (a *ConsoleAuth) Revoke(ctx context.Context, session ids.ID, now time.Time) error {
	_, err := a.Pool.Exec(ctx, `UPDATE tenancy.console_session SET revoked_at = $2
		WHERE session_id = $1 AND revoked_at IS NULL`, session, now)
	if err != nil {
		return fmt.Errorf("tenancy: end the console session: %w", err)
	}
	return nil
}

// InTx implements ports.ConsoleStore.
func (a *ConsoleAuth) InTx(ctx context.Context, fn func(tx db.DBTX) error) error {
	return db.InTx(ctx, a.Pool, func(tx pgx.Tx) error { return fn(tx) })
}

// AddOperator implements ports.ConsoleStore.
func (a *ConsoleAuth) AddOperator(ctx context.Context, op domain.Operator) error {
	_, err := a.Pool.Exec(ctx, `INSERT INTO tenancy.operator (operator_id, subject, display_name, status, created_at)
		VALUES ($1, $2, $3, $4, $5)`, op.ID, op.Subject, op.DisplayName, string(op.Status), op.CreatedAt)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return ErrOperatorExists
	}
	if err != nil {
		return fmt.Errorf("tenancy: add the operator: %w", err)
	}
	return nil
}

// SetOperatorStatus implements ports.ConsoleStore. Disabling ends every live session of the operator
// in the same transaction.
func (a *ConsoleAuth) SetOperatorStatus(ctx context.Context, subject string, status domain.OperatorStatus, now time.Time) (bool, error) {
	found := false
	err := db.InTx(ctx, a.Pool, func(tx pgx.Tx) error {
		var id ids.ID
		err := tx.QueryRow(ctx, `UPDATE tenancy.operator SET status = $2 WHERE subject = $1 RETURNING operator_id`,
			subject, string(status)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if status == domain.OperatorDisabled {
			_, err = tx.Exec(ctx, `UPDATE tenancy.console_session SET revoked_at = $2
				WHERE operator_id = $1 AND revoked_at IS NULL`, id, now)
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("tenancy: change the operator: %w", err)
	}
	return found, nil
}
