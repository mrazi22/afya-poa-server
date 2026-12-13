package app

import (
	"context"
	"errors"
	"io"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Owner is the clinic owner's side of the way out (design D6, steps 1 to 6), behind the owner's routes. Every call
// first asks Authz whether the signed-in person is the owner of the clinic they are working in, and with a fresh
// second factor for what changes something. It then does the use case of Exit for that clinic only: the clinic is
// the caller's, never an argument, so an owner cannot name another clinic. Each change writes its entry in the
// clinic's own chain of the audit trail in the same transaction.
type Owner struct {
	Exit  *Exit
	Authz ports.OwnerAuthz
	Facts ports.OwnerFacts
}

// NewOwner checks the parts.
func NewOwner(o *Owner) (*Owner, error) {
	if o.Exit == nil || o.Authz == nil || o.Facts == nil {
		return nil, errors.New("tenancy: Owner needs an Exit, an Authz and Facts")
	}
	return o, nil
}

func (o *Owner) record(f ports.OwnerFact, clinic ids.ID) func(ctx context.Context, tx db.DBTX) error {
	return func(ctx context.Context, tx db.DBTX) error { return o.Facts.Record(ctx, tx, f, clinic) }
}

// OwnerView is what the owner sees of the way out. It never carries a module's error text or where an object is
// kept.
type OwnerView struct {
	Status  domain.Status
	Mode    domain.Mode
	Bundles []domain.ExportBundle
	Erasure *domain.Erasure
	// CanClose is whether the owner may ask to close the clinic now.
	CanClose bool
	// Ready is whether a bundle can be built: every module that holds the clinic's data is registered and a store
	// exists. While it is false, asking for a bundle is refused.
	Ready bool
}

// View shows where the clinic's way out stands.
func (o *Owner) View(ctx context.Context) (OwnerView, error) {
	c, err := o.Authz.Authorize(ctx, ports.OwnerLook)
	if err != nil {
		return OwnerView{}, err
	}
	cl, err := o.Exit.clinic(ctx, c.Clinic)
	if err != nil {
		return OwnerView{}, err
	}
	v := OwnerView{Status: cl.Status, CanClose: domain.CanRequestClosure(cl.Kind, cl.Status)}
	v.Mode, _ = domain.ModeOf(cl.Status, cl.Reason)
	if v.Bundles, err = o.Exit.Store.Bundles(ctx, c.Clinic); err != nil {
		return OwnerView{}, err
	}
	if er, ok, err := o.Exit.Store.Erasure(ctx, c.Clinic); err != nil {
		return OwnerView{}, err
	} else if ok {
		v.Erasure = &er
	}
	_, planErr := o.Exit.plan()
	v.Ready = planErr == nil && o.Exit.Blobs != nil
	return v, nil
}

// RequestClosure closes the clinic: SUSPENDED for CLOSURE, in WIND_DOWN.
func (o *Owner) RequestClosure(ctx context.Context) (domain.Transition, error) {
	c, err := o.Authz.Authorize(ctx, ports.OwnerManage)
	if err != nil {
		return domain.Transition{}, err
	}
	return o.Exit.RequestClosure(ctx, c.Clinic, c.User, o.record(ports.OwnerClosureRequested, c.Clinic))
}

// StartExport builds the export bundle, or carries on the one being built. It returns the bundle and
// ErrExportIncomplete when a module could not write its part: asking again retries only that part.
func (o *Owner) StartExport(ctx context.Context) (domain.ExportBundle, error) {
	c, err := o.Authz.Authorize(ctx, ports.OwnerManage)
	if err != nil {
		return domain.ExportBundle{}, err
	}
	return o.Exit.StartExport(ctx, c.Clinic, OwnerActor(c.User), o.record(ports.OwnerExportCreated, c.Clinic))
}

// Bundle returns one of the clinic's bundles.
func (o *Owner) Bundle(ctx context.Context, bundle ids.ID) (domain.ExportBundle, error) {
	c, err := o.Authz.Authorize(ctx, ports.OwnerLook)
	if err != nil {
		return domain.ExportBundle{}, err
	}
	return o.Exit.Bundle(ctx, c.Clinic, bundle)
}

// ConfirmExport records that the owner has their records: they type the clinic's name. A clinic that was only
// suspended is archived, and the 14 days of cooling-off begin.
func (o *Owner) ConfirmExport(ctx context.Context, bundle ids.ID, typedName string) (domain.Erasure, error) {
	c, err := o.Authz.Authorize(ctx, ports.OwnerManage)
	if err != nil {
		return domain.Erasure{}, err
	}
	return o.Exit.ConfirmExport(ctx, c.Clinic, bundle, typedName, OwnerActor(c.User), o.record(ports.OwnerExportConfirmed, c.Clinic))
}

// Download writes the bundle as a zip after every part and the manifest have been checked.
func (o *Owner) Download(ctx context.Context, bundle ids.ID, w io.Writer) error {
	c, err := o.Authz.Authorize(ctx, ports.OwnerManage)
	if err != nil {
		return err
	}
	return o.Exit.WriteBundle(ctx, c.Clinic, bundle, w)
}
