package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Provisioning is what the console process runs when Tenancy creates a clinic: the clinic's
// organisation in Keycloak and the invitation of its first owner. It is the part of Staff that needs
// no clinic context and no sign-in, so a process whose database role may not touch Identity's tables
// can run it through one reviewed door (ADR 0011).
type Provisioning struct {
	Invites   ports.OwnerInvites
	Directory ports.Directory
	// Mailer delivers the invitation by mail. Nil means it is not mailed: the link is returned to the
	// operator, who passes it on (ADR 0012).
	Mailer  ports.StaffMailer
	Sealer  ports.Sealer
	Secrets Secrets
	Clock   clock.Clock
	// WebBase is the web app's address with no path, https (http only for localhost): where the
	// invitation link points.
	WebBase string
}

// NewProvisioning checks the neighbours and returns the service. Nothing is optional.
func NewProvisioning(p Provisioning) (*Provisioning, error) {
	if p.Invites == nil || p.Directory == nil || p.Sealer == nil || p.Secrets.Hasher == nil {
		return nil, errors.New("identity: provisioning needs Invites, Directory, Sealer and a Hasher")
	}
	u, err := url.Parse(p.WebBase)
	local := u != nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(u.Scheme == "http" && local)) {
		return nil, errors.New("identity: provisioning WebBase must be an https address with no path")
	}
	p.WebBase = strings.TrimRight(p.WebBase, "/")
	if p.Clock == nil {
		p.Clock = clock.System{}
	}
	return &p, nil
}

// OwnerInvitation is a link for the first owner to accept. It exists only in the answer that made it:
// the database keeps a hash of the token, so the link cannot be shown again, only replaced.
type OwnerInvitation struct {
	Link      string
	ExpiresAt time.Time
}

// ReissueRequest is what a fresh link for a clinic's first owner needs.
type ReissueRequest struct {
	Clinic      ids.ID
	Slug        string
	DisplayName string
}

func platformOnly(ctx context.Context) (ids.ID, error) {
	who, ok := principal.From(ctx)
	if !ok || who.Kind != principal.Platform || who.ID.IsZero() {
		return ids.ID{}, ErrNotPlatform
	}
	return who.ID, nil
}

// ProvisionClinic sets a clinic up and discards the link; it is what the API-side contract asks. The
// console uses SetUpClinic, which returns it.
func (p *Provisioning) ProvisionClinic(ctx context.Context, r ProvisionRequest) error {
	_, err := p.SetUpClinic(ctx, r)
	return err
}

// SetUpClinic sets a clinic up on the Identity side. Only the platform operator may call it. It makes
// the Keycloak organisation if it is missing and, unless the clinic's owner has already joined, writes
// the owner's invitation and returns its link (and mails it when there is a Mailer). Calling it again
// before the owner joins writes a fresh invitation (the earlier link keeps working until it expires or
// is used), because a link cannot be recovered. The invitation is written before it is mailed, so a mail
// that fails leaves a row that was never delivered and the retry writes another. A zero OwnerInvitation
// means nobody needs inviting: the owner has joined.
func (p *Provisioning) SetUpClinic(ctx context.Context, r ProvisionRequest) (OwnerInvitation, error) {
	by, err := platformOnly(ctx)
	if err != nil {
		return OwnerInvitation{}, err
	}
	email, err := domain.NormalizeEmail(r.OwnerEmail)
	if err != nil {
		return OwnerInvitation{}, err
	}
	if r.Slug == "" {
		return OwnerInvitation{}, errors.New("identity: provisioning needs the clinic's address")
	}
	if err := p.Directory.EnsureOrganisation(ctx, r.Clinic, r.Slug, r.DisplayName); err != nil {
		return OwnerInvitation{}, fmt.Errorf("identity: the Keycloak organisation could not be made: %w", err)
	}
	emailHash, err := p.Secrets.HashEmail(email)
	if err != nil {
		return OwnerInvitation{}, err
	}
	sealed, err := p.Sealer.Seal(ctx, r.Clinic, []byte(email))
	if err != nil {
		return OwnerInvitation{}, err
	}
	token, err := p.Secrets.NewToken()
	if err != nil {
		return OwnerInvitation{}, err
	}
	inv := domain.NewInvitation(ids.New(), r.Clinic, emailHash, domain.Owner, p.Secrets.HashInvitationToken(token), by, p.Clock.Now())
	wrote, err := p.Invites.InviteFirstOwner(ctx, inv, sealed)
	if err != nil {
		return OwnerInvitation{}, err
	}
	if !wrote { // the owner has joined: there is nobody to invite
		return OwnerInvitation{}, nil
	}
	out := OwnerInvitation{Link: p.link(r.Slug, token), ExpiresAt: inv.ExpiresAt}
	if p.Mailer != nil {
		if err := p.Mailer.SendInvitation(ctx, ports.InvitationMessage{
			Clinic: r.Clinic, Invitation: inv.ID, To: email, Role: domain.Owner, ClinicName: r.DisplayName, Link: out.Link,
		}); err != nil {
			return OwnerInvitation{}, fmt.Errorf("identity: the invitation could not be sent: %w", err)
		}
	}
	return out, nil
}

// ReissueOwnerInvitation writes a fresh link for a clinic whose owner has not joined: for when the page
// that showed the first one was closed, or the link ran out. The address is the one of the clinic's
// latest invitation, which the database copies, so it is not asked for again. It is not mailed: it is
// the operator's to pass on. A zero OwnerInvitation means the owner has joined. ErrNoOwnerInvitation
// when the clinic's setup never wrote one (run its setup first).
func (p *Provisioning) ReissueOwnerInvitation(ctx context.Context, r ReissueRequest) (OwnerInvitation, error) {
	by, err := platformOnly(ctx)
	if err != nil {
		return OwnerInvitation{}, err
	}
	if r.Slug == "" {
		return OwnerInvitation{}, errors.New("identity: reissuing needs the clinic's address")
	}
	token, err := p.Secrets.NewToken()
	if err != nil {
		return OwnerInvitation{}, err
	}
	// The address hash is copied by the database; this one only fills the struct and is not written.
	inv := domain.NewInvitation(ids.New(), r.Clinic, nil, domain.Owner, p.Secrets.HashInvitationToken(token), by, p.Clock.Now())
	wrote, err := p.Invites.ReinviteFirstOwner(ctx, inv)
	if err != nil {
		return OwnerInvitation{}, err
	}
	if !wrote {
		return OwnerInvitation{}, nil
	}
	return OwnerInvitation{Link: p.link(r.Slug, token), ExpiresAt: inv.ExpiresAt}, nil
}

// OwnerState says whether a clinic's first owner has joined, is awaited or ran out of time. Only the
// platform operator may ask.
func (p *Provisioning) OwnerState(ctx context.Context, clinic ids.ID) (ports.OwnerState, error) {
	if _, err := platformOnly(ctx); err != nil {
		return ports.OwnerState{}, err
	}
	return p.Invites.OwnerState(ctx, clinic)
}

func (p *Provisioning) link(slug, token string) string {
	return fmt.Sprintf("%s/c/%s/staff/accept?token=%s", p.WebBase, url.PathEscape(slug), url.QueryEscape(token))
}
