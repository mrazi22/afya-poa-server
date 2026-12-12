package postgres

import (
	"context"
	"fmt"
	"strings"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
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
