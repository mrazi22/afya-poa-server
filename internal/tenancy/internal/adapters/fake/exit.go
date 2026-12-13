package fake

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var _ ports.ExitStore = (*Store)(nil)

// exitState is the fake's export and erasure tables.
type exitState struct {
	bundles     map[ids.ID]domain.ExportBundle
	order       []ids.ID
	erasures    map[ids.ID]domain.Erasure
	suspendedAt map[ids.ID]time.Time
	destroyed   map[ids.ID]bool
}

func newExitState() exitState {
	return exitState{bundles: map[ids.ID]domain.ExportBundle{}, erasures: map[ids.ID]domain.Erasure{}, suspendedAt: map[ids.ID]time.Time{}, destroyed: map[ids.ID]bool{}}
}

func (e exitState) clone() exitState {
	out := exitState{bundles: make(map[ids.ID]domain.ExportBundle, len(e.bundles)), order: slices.Clone(e.order),
		erasures: cloneMap(e.erasures), suspendedAt: cloneMap(e.suspendedAt), destroyed: cloneMap(e.destroyed)}
	for k, v := range e.bundles {
		v.Progress = slices.Clone(v.Progress)
		out.bundles[k] = v
	}
	for k, v := range out.erasures {
		v.StepsDone = slices.Clone(v.StepsDone)
		out.erasures[k] = v
	}
	return out
}

// SetSuspendedAt sets when a clinic was suspended, for tests of the clock that archives.
func (s *Store) SetSuspendedAt(clinic ids.ID, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bill.exit.suspendedAt[clinic] = at
}

// TamperBundle changes a stored bundle behind the use cases' back, for tests of tampering.
func (s *Store) TamperBundle(id ids.ID, f func(b *domain.ExportBundle)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.bill.exit.bundles[id]
	f(&b)
	s.bill.exit.bundles[id] = b
}

func (s *Store) exitDo(name string, f func(b *billing) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed(name); err != nil {
		return err
	}
	return s.transact(f)
}

// statusChange is the part of a move every exit transition shares.
func (b *billing) statusChange(clinic ids.ID, c domain.Clinic, to domain.Status, why domain.Reason, actor, reason, note string) domain.Transition {
	mode, _ := domain.ModeOf(to, why)
	out := domain.Transition{From: c.Status, To: to, Reason: why, Mode: mode}
	c.Status, c.Reason = to, why
	b.clinics[clinic] = c
	b.history = append(b.history, HistoryRow{Clinic: clinic, From: out.From, To: to, Actor: actor, Reason: reason, Note: note})
	return out
}

// RequestClosure implements ports.ExitStore.
func (s *Store) RequestClosure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := s.exitDo("RequestClosure", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		if !domain.CanRequestClosure(c.Kind, c.Status) {
			return ports.ErrCannotChange
		}
		out = b.statusChange(clinic, c, domain.Suspended, domain.Closure, actor, string(domain.Closure), "")
		b.exit.suspendedAt[clinic] = now
		b.raise(clinic, domain.EventFor(domain.Suspended), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: out.To, Reason: out.Reason, Mode: out.Mode})
		return record(ctx, nil)
	})
	return out, err
}

// Archive implements ports.ExitStore.
func (s *Store) Archive(ctx context.Context, clinic ids.ID, actor, note string, auto bool, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := s.exitDo("Archive", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		if !domain.CanArchive(c.Kind, c.Status) || (auto && !domain.ArchiveDue(c.Kind, c.Status, c.Reason, b.exit.suspendedAt[clinic], now)) {
			return ports.ErrCannotChange
		}
		out = b.archive(clinic, c, actor, note)
		if _, ok := b.exit.erasures[clinic]; !ok {
			b.exit.erasures[clinic] = domain.Erasure{Clinic: clinic, Status: domain.ErasureAwaiting, CreatedAt: now}
		}
		return record(ctx, nil)
	})
	return out, err
}

func (b *billing) archive(clinic ids.ID, c domain.Clinic, actor, note string) domain.Transition {
	out := b.statusChange(clinic, c, domain.Archived, "", actor, "ARCHIVED", note)
	b.raise(clinic, domain.EventFor(domain.Archived), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: out.To, Mode: out.Mode})
	return out
}

// Reopen implements ports.ExitStore.
func (s *Store) Reopen(ctx context.Context, clinic ids.ID, actor, note string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := s.exitDo("Reopen", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		if !domain.CanReopen(c.Kind, c.Status) {
			return ports.ErrCannotChange
		}
		if e, ok := b.exit.erasures[clinic]; ok {
			if e.Status == domain.ErasureErasing || e.Status == domain.ErasureDone {
				return domain.ErrErasureStarted
			}
			delete(b.exit.erasures, clinic)
		}
		out = b.statusChange(clinic, c, domain.Active, "", actor, "REOPENED", note)
		delete(b.exit.suspendedAt, clinic)
		b.raise(clinic, domain.EventFor(domain.Active), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: out.To, Mode: out.Mode})
		return record(ctx, nil)
	})
	return out, err
}

// DueForArchive implements ports.ExitStore.
func (s *Store) DueForArchive(_ context.Context, now time.Time) ([]ids.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("DueForArchive"); err != nil {
		return nil, err
	}
	var out []ids.ID
	for id, c := range s.clinics {
		if domain.ArchiveDue(c.Kind, c.Status, c.Reason, s.bill.exit.suspendedAt[id], now) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b ids.ID) int { return compareIDs(a, b) })
	return out, nil
}

func compareIDs(a, b ids.ID) int {
	switch x, y := a.String(), b.String(); {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

// BeginBundle implements ports.ExitStore.
func (s *Store) BeginBundle(ctx context.Context, id, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.ExportBundle, error) {
	var out domain.ExportBundle
	err := s.exitDo("BeginBundle", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		if !domain.CanExport(c.Status) {
			return ports.ErrCannotChange
		}
		for _, bid := range b.exit.order {
			if x := b.exit.bundles[bid]; x.Clinic == clinic && x.Status == domain.BundleBuilding {
				out = x
				return nil
			}
		}
		out = domain.ExportBundle{ID: id, Clinic: clinic, Status: domain.BundleBuilding, Prefix: domain.BundlePrefix(clinic, id), RequestedBy: actor, RequestedAt: now}
		b.exit.bundles[id] = out
		b.exit.order = append(b.exit.order, id)
		return record(ctx, nil)
	})
	return out, err
}

// Bundle implements ports.ExitStore.
func (s *Store) Bundle(_ context.Context, id ids.ID) (domain.ExportBundle, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Bundle"); err != nil {
		return domain.ExportBundle{}, false, err
	}
	b, ok := s.bill.exit.bundles[id]
	b.Progress = slices.Clone(b.Progress)
	return b, ok, nil
}

// Bundles implements ports.ExitStore.
func (s *Store) Bundles(_ context.Context, clinic ids.ID) ([]domain.ExportBundle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Bundles"); err != nil {
		return nil, err
	}
	var out []domain.ExportBundle
	for i := len(s.bill.exit.order) - 1; i >= 0; i-- {
		if b := s.bill.exit.bundles[s.bill.exit.order[i]]; b.Clinic == clinic {
			b.Progress = slices.Clone(b.Progress)
			out = append(out, b)
		}
	}
	return out, nil
}

func (b *billing) progress(bundle ids.ID, module string, f func(p *domain.ModuleProgress)) error {
	x, ok := b.exit.bundles[bundle]
	if !ok || x.Status != domain.BundleBuilding {
		return ports.ErrCannotChange
	}
	i := slices.IndexFunc(x.Progress, func(p domain.ModuleProgress) bool { return p.Module == module })
	if i < 0 {
		x.Progress = append(x.Progress, domain.ModuleProgress{Module: module})
		slices.SortFunc(x.Progress, func(a, b domain.ModuleProgress) int { return strings.Compare(a.Module, b.Module) })
		i = slices.IndexFunc(x.Progress, func(p domain.ModuleProgress) bool { return p.Module == module })
	}
	x.Progress[i].Attempts++
	f(&x.Progress[i])
	b.exit.bundles[bundle] = x
	return nil
}

// FinishModule implements ports.ExitStore.
func (s *Store) FinishModule(_ context.Context, bundle ids.ID, module string, files []domain.ExportFile, _ time.Time) error {
	return s.exitDo("FinishModule", func(b *billing) error {
		return b.progress(bundle, module, func(p *domain.ModuleProgress) { p.Done, p.Files, p.LastError = true, slices.Clone(files), "" })
	})
}

// FailModule implements ports.ExitStore.
func (s *Store) FailModule(_ context.Context, bundle ids.ID, module, what string, _ time.Time) error {
	return s.exitDo("FailModule", func(b *billing) error {
		return b.progress(bundle, module, func(p *domain.ModuleProgress) { p.Done, p.LastError = false, what })
	})
}

// Ready implements ports.ExitStore.
func (s *Store) Ready(_ context.Context, bundle ids.ID, m domain.Manifest, now time.Time) (domain.ExportBundle, error) {
	var out domain.ExportBundle
	err := s.exitDo("Ready", func(b *billing) error {
		x, ok := b.exit.bundles[bundle]
		if !ok || x.Status != domain.BundleBuilding {
			return ports.ErrCannotChange
		}
		x.Status, x.Manifest, x.Checksum, x.ReadyAt, x.ExpiresAt = domain.BundleReady, &m, m.Checksum(), now, now.Add(domain.BundleLifetime)
		b.exit.bundles[bundle] = x
		out = x
		return nil
	})
	return out, err
}

// ExpireBundles implements ports.ExitStore.
func (s *Store) ExpireBundles(_ context.Context, now time.Time) ([]domain.ExportBundle, error) {
	var out []domain.ExportBundle
	err := s.exitDo("ExpireBundles", func(b *billing) error {
		for _, id := range b.exit.order {
			x := b.exit.bundles[id]
			if x.Status == domain.BundleReady && !x.Confirmed() && !now.Before(x.ExpiresAt) {
				x.Status = domain.BundleExpired
				b.exit.bundles[id] = x
				out = append(out, x)
			}
		}
		return nil
	})
	return out, err
}

// Confirm implements ports.ExitStore.
func (s *Store) Confirm(ctx context.Context, clinic, bundle ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error) {
	var out domain.Erasure
	err := s.exitDo("Confirm", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		x, ok := b.exit.bundles[bundle]
		if !ok || x.Clinic != clinic {
			return ports.ErrNoBundle
		}
		e, has := b.exit.erasures[clinic]
		if has && (e.Status == domain.ErasureErasing || e.Status == domain.ErasureDone) {
			return domain.ErrErasureStarted
		}
		if has && e.Status == domain.ErasureCooling {
			if e.Bundle == bundle {
				out = e
				return nil
			}
			return ports.ErrCannotChange
		}
		if !domain.CanConfirmExport(c.Status) || c.Kind != domain.Real || x.Status != domain.BundleReady || x.Confirmed() || !now.Before(x.ExpiresAt) {
			return ports.ErrCannotChange
		}
		if c.Status == domain.Suspended {
			b.archive(clinic, c, actor, "export confirmed")
		}
		x.ConfirmedBy, x.ConfirmedAt = actor, now
		b.exit.bundles[bundle] = x
		if !has {
			e = domain.Erasure{Clinic: clinic, CreatedAt: now}
		}
		e.Status, e.Bundle, e.ConfirmedBy, e.ConfirmedAt, e.CoolingUntil = domain.ErasureCooling, bundle, actor, now, now.Add(domain.CoolingOff)
		b.exit.erasures[clinic] = e
		out = e
		return record(ctx, nil)
	})
	return out, err
}

// Erasure implements ports.ExitStore.
func (s *Store) Erasure(_ context.Context, clinic ids.ID) (domain.Erasure, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Erasure"); err != nil {
		return domain.Erasure{}, false, err
	}
	e, ok := s.bill.exit.erasures[clinic]
	e.StepsDone = slices.Clone(e.StepsDone)
	return e, ok, nil
}

// BeginErasure implements ports.ExitStore.
func (s *Store) BeginErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error) {
	var out domain.Erasure
	err := s.exitDo("BeginErasure", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		e, has := b.exit.erasures[clinic]
		if c.Kind != domain.Real || c.Status != domain.Archived || !has || !e.CanBegin(now) {
			return domain.ErrNotReadyToErase
		}
		if e.Status == domain.ErasureErasing {
			out = e
			return nil
		}
		e.Status, e.StartedBy, e.StartedAt = domain.ErasureErasing, actor, now
		b.exit.erasures[clinic] = e
		out = e
		return record(ctx, nil)
	})
	return out, err
}

// FinishStep implements ports.ExitStore.
func (s *Store) FinishStep(_ context.Context, clinic ids.ID, step string) error {
	return s.exitDo("FinishStep", func(b *billing) error {
		e, ok := b.exit.erasures[clinic]
		if !ok || e.Status != domain.ErasureErasing {
			return ports.ErrCannotChange
		}
		if !e.Done(step) {
			e.StepsDone = append(e.StepsDone, step)
			b.exit.erasures[clinic] = e
		}
		return nil
	})
}

// FinishErasure implements ports.ExitStore.
func (s *Store) FinishErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("FinishErasure"); err != nil {
		return err
	}
	changed := false
	err := s.transact(func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		e, has := b.exit.erasures[clinic]
		if has && e.Status == domain.ErasureDone {
			return nil
		}
		if !has || e.Status != domain.ErasureErasing || c.Status != domain.Archived {
			return ports.ErrCannotChange
		}
		slug := string(c.Slug)
		b.history = append(b.history, HistoryRow{Clinic: clinic, From: c.Status, To: domain.Deleted, Actor: actor, Reason: "ERASED"})
		c.Status, c.Reason = domain.Deleted, ""
		c.LegalName, c.DisplayName, c.Address, c.PublicPhone, c.ContactEmail, c.OwnerEmail, c.FacilityReg, c.TaxPIN = domain.Blank, domain.Blank, "", "", "", "", "", ""
		b.clinics[clinic] = c
		e.Status, e.FinishedAt = domain.ErasureDone, now
		if !e.Done(domain.StepKeys) {
			e.StepsDone = append(e.StepsDone, domain.StepKeys)
		}
		b.exit.erasures[clinic] = e
		b.raise(clinic, domain.EventErased, domain.ClinicErased{ClinicID: clinic, Slug: slug})
		changed = true
		return record(ctx, nil)
	})
	if err != nil {
		return err
	}
	if changed {
		for i, k := range s.keys[clinic] {
			if k.Status != "DESTROYED" {
				s.keys[clinic][i].Status = "DESTROYED"
			}
		}
	}
	return nil
}

// MarkReset implements ports.ExitStore.
func (s *Store) MarkReset(ctx context.Context, clinic ids.ID, actor string, _ time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	return s.exitDo("MarkReset", func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		if c.Kind != domain.Demo {
			return domain.ErrRealClinic
		}
		if c.Status == domain.Deleted {
			return ports.ErrCannotChange
		}
		b.raise(clinic, domain.EventDemoReset, domain.DemoReset{ClinicID: clinic})
		return record(ctx, nil)
	})
}
