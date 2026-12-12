package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Provisioner is the console's side: it creates clinics and runs the saga that sets each one up.
// Everything it does is for the platform operator.
type Provisioner struct {
	Console  ports.Console
	Vault    ports.Vault
	Identity ports.Identity
	Clock    clock.Clock
	Log      *slog.Logger
}

// NewProvisioner checks the dependencies.
func NewProvisioner(p *Provisioner) (*Provisioner, error) {
	if p.Console == nil || p.Vault == nil || p.Identity == nil {
		return nil, errors.New("tenancy: a Provisioner needs a Console store, a Vault and an Identity")
	}
	if p.Clock == nil {
		p.Clock = clock.System{}
	}
	if p.Log == nil {
		p.Log = slog.Default()
	}
	return p, nil
}

// Provisioning is where a clinic's creation stands.
type Provisioning struct {
	Clinic ids.ID
	Slug   string
	// Created is true when this call made the clinic, false when it found it already there.
	Created bool
	Steps   []domain.StepState
	// Done is true when every step is done.
	Done bool
	// Failed is the step that stopped the run, or nil. The clinic stays PENDING_SETUP and the
	// step can be run again.
	Failed *StepFailure
	// OwnerInvitation is the link for the clinic's first owner, when this call wrote one. It is the
	// only time it can be seen: it is not stored, so a lost answer needs ReissueOwnerInvitation. It is
	// set even when a later step failed, because the link was already made.
	OwnerInvitation *ports.OwnerInvitation
}

// StepFailure is the step that failed and what it said.
type StepFailure struct {
	Step    domain.Step
	Message string
}

// actor names who is acting, for the status history. It refuses anyone but the platform operator:
// this is the default-deny at the door of the console's use cases.
func actor(ctx context.Context) (string, error) {
	p, ok := principal.From(ctx)
	if !ok || p.Kind != principal.Platform || p.ID.IsZero() {
		return "", ErrNotAllowed
	}
	return "platform:" + p.ID.String(), nil
}

// CreateClinic creates a clinic PENDING_SETUP and runs its steps. It can be called again with the
// same id after a failure, a timeout or a double click: it finds the clinic and carries on from the
// step that stopped. A step that fails is not an error of this call; it is in the result.
func (p *Provisioner) CreateClinic(ctx context.Context, in domain.NewClinic) (Provisioning, error) {
	who, err := actor(ctx)
	if err != nil {
		return Provisioning{}, err
	}
	c, err := in.New(p.Clock.Now())
	if err != nil {
		return Provisioning{}, err
	}
	created, err := p.Console.Create(ctx, c, who)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: create the clinic: %w", err)
	}
	res, err := p.provision(ctx, c.ID)
	res.Created = created
	return res, err
}

// Provision runs the steps of a clinic that are not done, in order, and stops at the first that fails.
// Every step is safe to repeat, so this is also the retry button. A clinic whose steps are all done
// is left alone, whatever its status.
func (p *Provisioner) Provision(ctx context.Context, clinic ids.ID) (Provisioning, error) {
	if _, err := actor(ctx); err != nil {
		return Provisioning{}, err
	}
	return p.provision(ctx, clinic)
}

// Status returns where a clinic's creation stands without running anything.
func (p *Provisioner) Status(ctx context.Context, clinic ids.ID) (Provisioning, error) {
	if _, err := actor(ctx); err != nil {
		return Provisioning{}, err
	}
	c, ok, err := p.Console.Find(ctx, clinic)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return Provisioning{}, ErrNotFound
	}
	steps, err := p.Console.Steps(ctx, clinic)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: read the clinic's steps: %w", err)
	}
	return report(c, steps, nil), nil
}

func report(c domain.Clinic, steps []domain.StepState, failed *StepFailure) Provisioning {
	return Provisioning{Clinic: c.ID, Slug: c.Slug.String(), Steps: steps, Done: domain.Provisioned(steps), Failed: failed}
}

func (p *Provisioner) provision(ctx context.Context, id ids.ID) (Provisioning, error) {
	c, ok, err := p.Console.Find(ctx, id)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return Provisioning{}, ErrNotFound
	}
	if err := p.Console.EnsureSteps(ctx, id, domain.Steps); err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: add the clinic's steps: %w", err)
	}
	steps, err := p.Console.Steps(ctx, id)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: read the clinic's steps: %w", err)
	}
	if domain.Provisioned(steps) {
		return report(c, steps, nil), nil
	}
	// A step missing from a clinic that has moved on is a person's call, not something to run behind
	// their back.
	if c.Status != domain.PendingSetup {
		return report(c, steps, nil), ErrWrongState
	}

	var failed *StepFailure
	var invite *ports.OwnerInvitation
	for _, s := range steps {
		if s.Status == domain.StepDone {
			continue
		}
		if err := p.run(ctx, c, s.Step, &invite); err != nil {
			what := domain.ShortError(err.Error())
			p.Log.Warn("tenancy: a clinic's setup step failed", "clinic", id.String(), "step", string(s.Step), "error", what)
			if ferr := p.Console.Fail(ctx, id, s.Step, what); ferr != nil {
				return report(c, steps, nil), fmt.Errorf("tenancy: record that step %s failed (%v): %w", s.Step, what, ferr)
			}
			failed = &StepFailure{Step: s.Step, Message: what}
			break
		}
	}
	steps, err = p.Console.Steps(ctx, id)
	if err != nil {
		return Provisioning{}, fmt.Errorf("tenancy: read the clinic's steps: %w", err)
	}
	res := report(c, steps, failed)
	res.OwnerInvitation = invite
	return res, nil
}

// firstKey is the version every clinic starts with.
const firstKey = 1

func (p *Provisioner) run(ctx context.Context, c domain.Clinic, step domain.Step, invite **ports.OwnerInvitation) error {
	switch step {
	case domain.StepRegistry:
		return p.Console.Finish(ctx, c.ID, step)
	case domain.StepKey:
		if err := p.Vault.Create(ctx, c.ID, firstKey); err != nil {
			return fmt.Errorf("create the clinic's key: %w", err)
		}
		return p.Console.FinishKey(ctx, c.ID, firstKey)
	case domain.StepIdentity:
		inv, err := p.Identity.ProvisionClinic(ctx, ports.ProvisionRequest{
			Clinic: c.ID, Slug: c.Slug.String(), DisplayName: c.DisplayName, OwnerEmail: c.OwnerEmail,
		})
		if err != nil {
			return fmt.Errorf("set the clinic up in Identity: %w", err)
		}
		// Kept for the answer before the address is cleared: from here the link cannot be made again
		// without ReissueOwnerInvitation.
		if inv.Link != "" {
			*invite = &inv
		}
		return p.Console.FinishIdentity(ctx, c.ID)
	case domain.StepAnnounce:
		return p.Console.FinishAnnounce(ctx, c.ID, domain.ClinicCreated{
			ClinicID: c.ID, Slug: c.Slug.String(), Kind: c.Kind, Country: c.Country, Timezone: c.Timezone,
		})
	}
	return fmt.Errorf("unknown step %q", step)
}

// ReissueOwnerInvitation makes a fresh link for the clinic's first owner, for when the answer that
// showed the first was lost or the link ran out. It is for a clinic whose owner has not joined: when
// they have, it returns a zero invitation and writes nothing. ErrNoOwnerInvitation when the clinic's
// setup never got as far as writing one (run the setup instead).
func (p *Provisioner) ReissueOwnerInvitation(ctx context.Context, clinic ids.ID) (ports.OwnerInvitation, error) {
	if _, err := actor(ctx); err != nil {
		return ports.OwnerInvitation{}, err
	}
	c, ok, err := p.Console.Find(ctx, clinic)
	if err != nil {
		return ports.OwnerInvitation{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return ports.OwnerInvitation{}, ErrNotFound
	}
	if c.Status == domain.Archived || c.Status == domain.Deleted {
		return ports.OwnerInvitation{}, ErrWrongState
	}
	return p.Identity.ReissueOwnerInvitation(ctx, ports.ReissueRequest{Clinic: c.ID, Slug: c.Slug.String(), DisplayName: c.DisplayName})
}

// OwnerState says whether the clinic's first owner has joined, is still awaited or ran out of time.
func (p *Provisioner) OwnerState(ctx context.Context, clinic ids.ID) (ports.OwnerState, error) {
	if _, err := actor(ctx); err != nil {
		return ports.OwnerState{}, err
	}
	if _, ok, err := p.Console.Find(ctx, clinic); err != nil {
		return ports.OwnerState{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	} else if !ok {
		return ports.OwnerState{}, ErrNotFound
	}
	return p.Identity.OwnerState(ctx, clinic)
}
