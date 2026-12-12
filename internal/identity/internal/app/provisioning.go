package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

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
	Mailer    ports.StaffMailer
	Sealer    ports.Sealer
	Secrets   Secrets
	Clock     clock.Clock
	// WebBase is the web app's address with no path, https (http only for localhost): where the
	// invitation link points.
	WebBase string
}

// NewProvisioning checks the neighbours and returns the service. Nothing is optional.
func NewProvisioning(p Provisioning) (*Provisioning, error) {
	if p.Invites == nil || p.Directory == nil || p.Mailer == nil || p.Sealer == nil || p.Secrets.Hasher == nil {
		return nil, errors.New("identity: provisioning needs Invites, Directory, Mailer, Sealer and a Hasher")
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

// ProvisionClinic sets a clinic up on the Identity side. Only the platform operator may call it.
// Calling it again for a clinic whose owner has already joined makes the organisation if it is
// missing and does nothing more; calling it again before that sends a fresh invitation (the earlier
// link keeps working until it expires or is used), because a link cannot be recovered to be sent
// again. The invitation is written before it is sent, so a mail that fails leaves a row that was
// never delivered and the retry sends another.
func (p *Provisioning) ProvisionClinic(ctx context.Context, r ProvisionRequest) error {
	who, ok := principal.From(ctx)
	if !ok || who.Kind != principal.Platform || who.ID.IsZero() {
		return ErrNotPlatform
	}
	email, err := domain.NormalizeEmail(r.OwnerEmail)
	if err != nil {
		return err
	}
	if r.Slug == "" {
		return errors.New("identity: provisioning needs the clinic's address")
	}
	if err := p.Directory.EnsureOrganisation(ctx, r.Clinic, r.Slug, r.DisplayName); err != nil {
		return fmt.Errorf("identity: the Keycloak organisation could not be made: %w", err)
	}
	emailHash, err := p.Secrets.HashEmail(email)
	if err != nil {
		return err
	}
	sealed, err := p.Sealer.Seal(ctx, r.Clinic, []byte(email))
	if err != nil {
		return err
	}
	token, err := p.Secrets.NewToken()
	if err != nil {
		return err
	}
	inv := domain.NewInvitation(ids.New(), r.Clinic, emailHash, domain.Owner, p.Secrets.HashInvitationToken(token), who.ID, p.Clock.Now())
	wrote, err := p.Invites.InviteFirstOwner(ctx, inv, sealed)
	if err != nil {
		return err
	}
	if !wrote { // the owner has joined: there is nobody to invite
		return nil
	}
	link := fmt.Sprintf("%s/c/%s/staff/accept?token=%s", p.WebBase, url.PathEscape(r.Slug), url.QueryEscape(token))
	if err := p.Mailer.SendInvitation(ctx, ports.InvitationMessage{
		Clinic: r.Clinic, Invitation: inv.ID, To: email, Role: domain.Owner, ClinicName: r.DisplayName, Link: link,
	}); err != nil {
		return fmt.Errorf("identity: the invitation could not be sent: %w", err)
	}
	return nil
}
