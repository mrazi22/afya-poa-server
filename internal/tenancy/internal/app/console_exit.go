package app

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ExitOverview shows a clinic's export bundles and erasure.
func (c *Console) ExitOverview(ctx context.Context, clinic ids.ID) (ExitView, error) {
	if _, err := c.operator(ctx); err != nil {
		return ExitView{}, err
	}
	return c.Exit.Overview(ctx, clinic)
}

// PrepareExport builds the clinic's export bundle on the operator's behalf, with a fresh second factor.
func (c *Console) PrepareExport(ctx context.Context, clinic ids.ID) (domain.ExportBundle, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.ExportBundle{}, err
	}
	return c.Exit.PrepareExport(ctx, clinic, c.recorder(ports.FactExportPrepared, ports.Subject{Kind: "clinic", ID: clinic}))
}

// ArchiveClinic seals a suspended clinic, with a fresh second factor and a note.
func (c *Console) ArchiveClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.Transition{}, err
	}
	return c.Exit.Archive(ctx, clinic, note, c.recorder(ports.FactClinicArchived, ports.Subject{Kind: "clinic", ID: clinic}))
}

// ReopenClinic brings an archived clinic back to ACTIVE, with a fresh second factor and a note.
func (c *Console) ReopenClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.Transition{}, err
	}
	return c.Exit.Reopen(ctx, clinic, note, c.recorder(ports.FactClinicReopened, ports.Subject{Kind: "clinic", ID: clinic}))
}

// EraseClinic erases a clinic whose owner confirmed its export and whose cooling-off is over: the operator types
// the clinic's name and has a fresh second factor. The entry that says it began is written when it begins; the
// entries that say it ended and the key was destroyed are written together, in the transaction that ends it.
func (c *Console) EraseClinic(ctx context.Context, clinic ids.ID, typedName string) error {
	if _, err := c.sensitive(ctx); err != nil {
		return err
	}
	s := ports.Subject{Kind: "clinic", ID: clinic}
	finish := func(ctx context.Context, tx db.DBTX) error {
		if err := c.Facts.RecordPlatform(ctx, tx, ports.FactClinicErased, s); err != nil {
			return err
		}
		return c.Facts.RecordPlatform(ctx, tx, ports.FactKeyDestroyed, s)
	}
	return c.Exit.Erase(ctx, clinic, typedName, c.recorder(ports.FactErasureStarted, s), finish)
}

// ResetDemo erases a DEMO clinic's data so the demo starts again, with a fresh second factor. A REAL clinic is refused.
func (c *Console) ResetDemo(ctx context.Context, clinic ids.ID) error {
	if _, err := c.sensitive(ctx); err != nil {
		return err
	}
	return c.Exit.ResetDemo(ctx, clinic, c.recorder(ports.FactDemoReset, ports.Subject{Kind: "clinic", ID: clinic}))
}
