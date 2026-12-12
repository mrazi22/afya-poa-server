package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// OwnerInvites implements ports.OwnerInvites through identity.invite_first_owner, the one reviewed
// door the console role has into Identity. The pool is the console's: the function runs as its own
// narrow owner, so nothing here needs a clinic context and nothing else of Identity is reachable.
type OwnerInvites struct{ Pool db.DBTX }

var _ ports.OwnerInvites = (*OwnerInvites)(nil)

// InviteFirstOwner implements ports.OwnerInvites.
func (o *OwnerInvites) InviteFirstOwner(ctx context.Context, i domain.Invitation, emailSealed []byte) (bool, error) {
	if strings.ToUpper(string(i.Role)) != "OWNER" {
		return false, fmt.Errorf("identity: only an owner is invited through this door, not %q", i.Role)
	}
	var wrote bool
	err := o.Pool.QueryRow(ctx, `SELECT identity.invite_first_owner($1, $2, $3, $4, $5, $6, $7, $8)`,
		i.ID, i.Clinic, i.EmailHash, emailSealed, i.TokenHash, i.InvitedBy, i.CreatedAt, i.ExpiresAt).Scan(&wrote)
	if err != nil {
		return false, fmt.Errorf("identity: invite the first owner: %w", err)
	}
	return wrote, nil
}

// ReinviteFirstOwner implements ports.OwnerInvites through identity.reinvite_first_owner.
func (o *OwnerInvites) ReinviteFirstOwner(ctx context.Context, i domain.Invitation) (bool, error) {
	if strings.ToUpper(string(i.Role)) != "OWNER" {
		return false, fmt.Errorf("identity: only an owner is invited through this door, not %q", i.Role)
	}
	var wrote bool
	err := o.Pool.QueryRow(ctx, `SELECT identity.reinvite_first_owner($1, $2, $3, $4, $5, $6)`,
		i.ID, i.Clinic, i.TokenHash, i.InvitedBy, i.CreatedAt, i.ExpiresAt).Scan(&wrote)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "P0002" { // no_data_found: there is nothing to copy
		return false, ports.ErrNoOwnerInvitation
	}
	if err != nil {
		return false, fmt.Errorf("identity: issue the first owner's invitation again: %w", err)
	}
	return wrote, nil
}

// OwnerState implements ports.OwnerInvites through identity.owner_state.
func (o *OwnerInvites) OwnerState(ctx context.Context, clinic ids.ID) (ports.OwnerState, error) {
	var state string
	var at *time.Time
	if err := o.Pool.QueryRow(ctx, `SELECT state, at FROM identity.owner_state($1)`, clinic).Scan(&state, &at); err != nil {
		return ports.OwnerState{}, fmt.Errorf("identity: read the first owner's state: %w", err)
	}
	out := ports.OwnerState{}
	switch state {
	case "NONE":
		out.Status = ports.OwnerNone
	case "WAITING":
		out.Status = ports.OwnerWaiting
	case "EXPIRED":
		out.Status = ports.OwnerExpired
	case "JOINED":
		out.Status = ports.OwnerJoined
	default:
		return ports.OwnerState{}, fmt.Errorf("identity: unknown owner state %q", state)
	}
	if at != nil {
		out.At = at.UTC()
	}
	return out, nil
}
