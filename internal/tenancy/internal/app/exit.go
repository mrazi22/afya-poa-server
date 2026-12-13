package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ErrEraseIncomplete means the erasure stopped half-way: a module, the store or the secrets store did not
// finish. What was done is kept and calling Erase again resumes from there. The key is destroyed only at the end.
var ErrEraseIncomplete = errors.New("tenancy: the erasure did not finish; it can be resumed")

// Errors the exit gives back as they are.
var (
	ErrNameMismatch       = domain.ErrNameMismatch
	ErrNotReadyToErase    = domain.ErrNotReadyToErase
	ErrParticipantMissing = domain.ErrParticipantMissing
	ErrNoBundleStore      = domain.ErrNoBundleStore
	ErrBundleNotReady     = domain.ErrBundleNotReady
	ErrExportIncomplete   = domain.ErrExportIncomplete
	ErrTampered           = domain.ErrTampered
	ErrRealClinic         = domain.ErrRealClinic
	ErrErasureStarted     = domain.ErrErasureStarted
)

// Exit is the clinic's way out: closure, the export bundle, archive, erasure and the destroying of its key,
// and the reset of a demo clinic. The owner's actions (closure, export, confirming) are methods that take who
// acted; the operator's read the operator from the context.
type Exit struct {
	Clinics ports.ClinicFinder
	Store   ports.ExitStore
	Vault   ports.Vault
	// Blobs is the object store for bundles. Nil means none is configured: no bundle can be made.
	Blobs ports.BundleStore
	// Participants are the modules that export and erase. Required names every module that holds a clinic's
	// data: an export or an erasure with one of them missing refuses, because a key destroyed over data nobody
	// erased leaves it unreadable but present, and a bundle without a module's part is not the clinic's records.
	Participants []ports.Participant
	Required     []string
	Clock        clock.Clock
	Log          *slog.Logger
}

// NewExit checks the dependencies and the list of modules.
func NewExit(e *Exit) (*Exit, error) {
	if e.Clinics == nil || e.Store == nil || e.Vault == nil {
		return nil, errors.New("tenancy: an Exit needs Clinics, a Store and a Vault")
	}
	seen := map[string]bool{}
	for _, p := range e.Participants {
		if !domain.ModuleName(p.Name) || seen[p.Name] || p.Exporter == nil || p.Eraser == nil {
			return nil, fmt.Errorf("tenancy: the exit participant %q is not valid: it needs a unique name, an exporter and an eraser", p.Name)
		}
		seen[p.Name] = true
	}
	req := map[string]bool{}
	for _, n := range e.Required {
		if !domain.ModuleName(n) || req[n] {
			return nil, fmt.Errorf("tenancy: the required module %q is not a valid, unique name", n)
		}
		req[n] = true
	}
	if e.Clock == nil {
		e.Clock = clock.System{}
	}
	if e.Log == nil {
		e.Log = slog.Default()
	}
	return e, nil
}

func noRecord(context.Context, db.DBTX) error { return nil }

// plan is the modules in the order they run: the required ones in the order given, then any other that is
// registered by name. A required module that is not registered is ErrParticipantMissing, and so is a plan with
// no module at all.
func (e *Exit) plan() ([]ports.Participant, error) {
	byName := map[string]ports.Participant{}
	for _, p := range e.Participants {
		byName[p.Name] = p
	}
	var out []ports.Participant
	for _, n := range e.Required {
		p, ok := byName[n]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrParticipantMissing, n)
		}
		out = append(out, p)
		delete(byName, n)
	}
	var rest []ports.Participant
	for _, p := range byName {
		rest = append(rest, p)
	}
	slices.SortFunc(rest, func(a, b ports.Participant) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
	out = append(out, rest...)
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no module is registered", ErrParticipantMissing)
	}
	return out, nil
}

func (e *Exit) mapErr(err error) error {
	switch {
	case errors.Is(err, ports.ErrNoClinic), errors.Is(err, ports.ErrNoBundle):
		return ErrNotFound
	case errors.Is(err, ports.ErrCannotChange):
		return ErrWrongState
	}
	return err
}

// keySource gives the clinic's keys to the sealer from the registry's records and the secrets store.
type keySource struct {
	store ports.ExitStore
	vault ports.Vault
}

func (k keySource) get(ctx context.Context, clinic ids.ID, version int) ([]byte, error) {
	key, err := k.vault.Get(ctx, clinic, version)
	if err != nil {
		return nil, err
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("tenancy: the clinic's key has %d bytes, want %d", len(key), KeySize)
	}
	return key, nil
}

func (k keySource) Current(ctx context.Context, clinic ids.ID) (int, []byte, error) {
	recs, err := k.store.Keys(ctx, clinic)
	if err != nil {
		return 0, nil, err
	}
	for _, r := range recs {
		if r.Status == "ACTIVE" {
			key, err := k.get(ctx, clinic, r.Version)
			return r.Version, key, err
		}
	}
	return 0, nil, ErrNoKey
}

func (k keySource) Version(ctx context.Context, clinic ids.ID, version int) ([]byte, error) {
	recs, err := k.store.Keys(ctx, clinic)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.Version == version && r.Status != "DESTROYED" {
			return k.get(ctx, clinic, version)
		}
	}
	return nil, ErrNoKey
}

func (e *Exit) sealer() crypto.Sealer { return crypto.Sealer{Keys: keySource{e.Store, e.Vault}} }

func (e *Exit) clinic(ctx context.Context, id ids.ID) (domain.Clinic, error) {
	c, ok, err := e.Clinics.Find(ctx, id)
	if err != nil {
		return domain.Clinic{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return domain.Clinic{}, ErrNotFound
	}
	return c, nil
}

// OwnerActor is how the owner's actions are named in the clinic's history and in the bundle.
func OwnerActor(user ids.ID) string { return "owner:" + user.String() }

// --- The owner's side -------------------------------------------------------------------------

// RequestClosure is the owner closing the clinic: it becomes SUSPENDED with reason CLOSURE (WIND_DOWN), so
// consults already paid are finished and nothing new starts. The caller has checked the owner's fresh second factor.
func (e *Exit) RequestClosure(ctx context.Context, clinic, owner ids.ID, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	t, err := e.Store.RequestClosure(ctx, clinic, OwnerActor(owner), e.Clock.Now().UTC(), record)
	return t, e.mapErr(err)
}

// StartExport starts the clinic's export bundle, or carries on the one being built, and runs the modules
// that have not written their part. A module that fails leaves the bundle BUILDING with that part marked
// failed, and the call returns the bundle with ErrExportIncomplete; calling it again retries only that part.
func (e *Exit) StartExport(ctx context.Context, clinic ids.ID, by string, record func(ctx context.Context, tx db.DBTX) error) (domain.ExportBundle, error) {
	if e.Blobs == nil {
		return domain.ExportBundle{}, ErrNoBundleStore
	}
	plan, err := e.plan()
	if err != nil {
		return domain.ExportBundle{}, err
	}
	b, err := e.Store.BeginBundle(ctx, ids.New(), clinic, by, e.Clock.Now().UTC(), record)
	if err != nil {
		return domain.ExportBundle{}, e.mapErr(err)
	}
	return e.build(ctx, b, plan)
}

func (e *Exit) build(ctx context.Context, b domain.ExportBundle, plan []ports.Participant) (domain.ExportBundle, error) {
	failed := false
	for _, p := range plan {
		if i := slices.IndexFunc(b.Progress, func(m domain.ModuleProgress) bool { return m.Module == p.Name }); i >= 0 && b.Progress[i].Done {
			continue
		}
		w := &partWriter{e: e, clinic: b.Clinic, prefix: b.Prefix + p.Name + "/"}
		err := runExporter(ctx, p, b.Clinic, w)
		if err == nil {
			err = w.err
		}
		now := e.Clock.Now().UTC()
		if err != nil {
			e.Log.Error("tenancy: a module could not write its part of an export", "clinic", b.Clinic.String(), "module", p.Name, "error", err)
			if ferr := e.Store.FailModule(ctx, b.ID, p.Name, whyPartFailed(err), now); ferr != nil {
				return b, ferr
			}
			failed = true
			continue
		}
		if err := e.Store.FinishModule(ctx, b.ID, p.Name, w.files, now); err != nil {
			return b, err
		}
	}
	cur, ok, err := e.Store.Bundle(ctx, b.ID)
	if err != nil || !ok {
		return b, errors.Join(err, ErrNotFound)
	}
	if failed {
		return cur, ErrExportIncomplete
	}
	m := domain.Manifest{Version: domain.ManifestVersion, Clinic: b.Clinic, Bundle: b.ID, Built: e.Clock.Now().UTC()}
	for _, p := range plan {
		i := slices.IndexFunc(cur.Progress, func(x domain.ModuleProgress) bool { return x.Module == p.Name })
		if i < 0 || !cur.Progress[i].Done {
			return cur, ErrExportIncomplete
		}
		m.Modules = append(m.Modules, domain.ManifestModule{Module: p.Name, Files: cur.Progress[i].Files})
	}
	ready, err := e.Store.Ready(ctx, b.ID, m, e.Clock.Now().UTC())
	if err != nil {
		return cur, e.mapErr(err)
	}
	ready.Progress = cur.Progress
	return ready, nil
}

func runExporter(ctx context.Context, p ports.Participant, clinic ids.ID, w ports.BundleWriter) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the module panicked: %v", r)
		}
	}()
	return p.Exporter.ExportClinic(ctx, clinic, w)
}

// partWriter seals each part with the clinic's key and puts it in the store, keeping what a module wrote.
type partWriter struct {
	e      *Exit
	clinic ids.ID
	prefix string
	files  []domain.ExportFile
	err    error
}

func (w *partWriter) WritePart(ctx context.Context, name string, r io.Reader) error {
	if err := w.write(ctx, name, r); err != nil {
		w.err = err
		return err
	}
	return nil
}

func (w *partWriter) write(ctx context.Context, name string, r io.Reader) error {
	if err := domain.CleanPartName(name); err != nil {
		return err
	}
	plain, err := io.ReadAll(io.LimitReader(r, domain.MaxPartBytes+1))
	if err != nil {
		return fmt.Errorf("read the part %q: %w", name, err)
	}
	if len(plain) > domain.MaxPartBytes {
		return domain.ErrPartTooLarge
	}
	sealed, err := w.e.sealer().Seal(ctx, w.clinic, plain)
	if err != nil {
		return fmt.Errorf("seal the part %q: %w", name, err)
	}
	object := w.prefix + name
	if err := w.e.Blobs.Put(ctx, object, bytes.NewReader(sealed)); err != nil {
		return fmt.Errorf("store the part %q: %w", name, err)
	}
	sum := sha256.Sum256(plain)
	f := domain.ExportFile{Name: name, Bytes: int64(len(plain)), SHA256: hex.EncodeToString(sum[:]), Object: object}
	if i := slices.IndexFunc(w.files, func(x domain.ExportFile) bool { return x.Name == name }); i >= 0 {
		w.files[i] = f
	} else {
		w.files = append(w.files, f)
	}
	return nil
}

// Bundle returns one of the clinic's bundles with its progress.
func (e *Exit) Bundle(ctx context.Context, clinic, bundle ids.ID) (domain.ExportBundle, error) {
	b, ok, err := e.Store.Bundle(ctx, bundle)
	if err != nil {
		return domain.ExportBundle{}, err
	}
	if !ok || b.Clinic != clinic {
		return domain.ExportBundle{}, ErrNotFound
	}
	return b, nil
}

// ConfirmExport is the owner saying this bundle is the complete export: they type the clinic's name. A clinic
// that is only suspended becomes ARCHIVED, and the 14 days of cooling-off begin. The caller has checked the
// owner's fresh second factor. Confirming the same bundle again changes nothing.
func (e *Exit) ConfirmExport(ctx context.Context, clinic, bundle ids.ID, typedName string, by string, record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error) {
	c, err := e.clinic(ctx, clinic)
	if err != nil {
		return domain.Erasure{}, err
	}
	if !domain.NameMatches(typedName, c.DisplayName) {
		return domain.Erasure{}, ErrNameMismatch
	}
	er, err := e.Store.Confirm(ctx, clinic, bundle, by, e.Clock.Now().UTC(), record)
	return er, e.mapErr(err)
}

// WriteBundle writes the bundle as a zip: the manifest, then every part opened with the clinic's key. A bundle
// that is not READY or has expired is ErrBundleNotReady. Before anything is written every part is read, opened
// and checked against the manifest, and the manifest against its checksum: a part or manifest that does not match
// is ErrTampered and nothing is sent. The caller has checked the owner's fresh second factor.
func (e *Exit) WriteBundle(ctx context.Context, clinic, bundle ids.ID, w io.Writer) error {
	if e.Blobs == nil {
		return ErrNoBundleStore
	}
	b, err := e.Bundle(ctx, clinic, bundle)
	if err != nil {
		return err
	}
	if b.Status != domain.BundleReady || b.Manifest == nil || !e.Clock.Now().Before(b.ExpiresAt) {
		return ErrBundleNotReady
	}
	if !bytes.Equal(b.Manifest.Checksum(), b.Checksum) {
		return ErrTampered
	}
	files := b.Manifest.Modules
	for _, m := range files {
		for _, f := range m.Files {
			if _, err := e.readPart(ctx, clinic, f); err != nil {
				return err
			}
		}
	}
	zw := zip.NewWriter(w)
	put := func(name string, data []byte) error {
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	}
	if err := put("manifest.json", b.Manifest.Text()); err != nil {
		return err
	}
	for _, m := range files {
		for _, f := range m.Files {
			plain, err := e.readPart(ctx, clinic, f)
			if err != nil {
				return err
			}
			if err := put(m.Module+"/"+f.Name, plain); err != nil {
				return err
			}
		}
	}
	return zw.Close()
}

// readPart fetches a part, opens it with the clinic's key and checks its size and checksum.
func (e *Exit) readPart(ctx context.Context, clinic ids.ID, f domain.ExportFile) ([]byte, error) {
	rc, err := e.Blobs.Get(ctx, f.Object)
	if errors.Is(err, ports.ErrObjectNotFound) {
		return nil, ErrTampered
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	sealed, err := io.ReadAll(io.LimitReader(rc, domain.MaxPartBytes+1024))
	if err != nil {
		return nil, err
	}
	plain, err := e.sealer().Open(ctx, clinic, sealed)
	if errors.Is(err, crypto.ErrCannotOpen) {
		return nil, ErrTampered
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(plain)
	if int64(len(plain)) != f.Bytes || hex.EncodeToString(sum[:]) != f.SHA256 {
		return nil, ErrTampered
	}
	return plain, nil
}

// --- The operator's side ----------------------------------------------------------------------

// PrepareExport builds (or carries on) the clinic's export bundle on the operator's behalf, for a clinic that
// was archived without its owner starting one. The owner still confirms it.
func (e *Exit) PrepareExport(ctx context.Context, clinic ids.ID, record func(ctx context.Context, tx db.DBTX) error) (domain.ExportBundle, error) {
	who, err := actor(ctx)
	if err != nil {
		return domain.ExportBundle{}, err
	}
	return e.StartExport(ctx, clinic, who, record)
}

// Archive seals a suspended REAL clinic: only its owner can sign in, to download the bundle. The note says why.
func (e *Exit) Archive(ctx context.Context, clinic ids.ID, note string, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	who, err := actor(ctx)
	if err != nil {
		return domain.Transition{}, err
	}
	note, err = domain.CleanLifecycleNote(note)
	if err != nil {
		return domain.Transition{}, err
	}
	t, err := e.Store.Archive(ctx, clinic, who, note, false, e.Clock.Now().UTC(), record)
	return t, e.mapErr(err)
}

// Reopen brings an archived clinic back to ACTIVE and forgets its erasure, as long as the erasure has not begun.
func (e *Exit) Reopen(ctx context.Context, clinic ids.ID, note string, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	who, err := actor(ctx)
	if err != nil {
		return domain.Transition{}, err
	}
	note, err = domain.CleanLifecycleNote(note)
	if err != nil {
		return domain.Transition{}, err
	}
	t, err := e.Store.Reopen(ctx, clinic, who, note, e.Clock.Now().UTC(), record)
	return t, e.mapErr(err)
}

// Erase is the operator's last word, with the clinic's name typed. It needs the owner's confirmed export and the
// end of the cooling-off. Then each module erases its data (each is idempotent), the clinic's objects are deleted,
// and only then are the clinic's keys destroyed and the clinic turned into a tombstone. begin is written when the
// erasure starts, finish when it ends, each in the transaction of its change. If anything stops half-way the call
// returns ErrEraseIncomplete and what was done is kept; calling it again resumes, and the key is not touched.
func (e *Exit) Erase(ctx context.Context, clinic ids.ID, typedName string, begin, finish func(ctx context.Context, tx db.DBTX) error) error {
	who, err := actor(ctx)
	if err != nil {
		return err
	}
	c, err := e.clinic(ctx, clinic)
	if err != nil {
		return err
	}
	if c.Status == domain.Deleted {
		return ErrWrongState
	}
	if !domain.NameMatches(typedName, c.DisplayName) {
		return ErrNameMismatch
	}
	if e.Blobs == nil {
		return ErrNoBundleStore
	}
	plan, err := e.plan()
	if err != nil {
		return err
	}
	now := e.Clock.Now().UTC()
	er, err := e.Store.BeginErasure(ctx, clinic, who, now, begin)
	if err != nil {
		return e.mapErr(err)
	}
	proof := ports.ErasureProof{Kind: ports.EraseClinic, Clinic: clinic, Bundle: er.Bundle, ConfirmedAt: er.ConfirmedAt, CoolingUntil: er.CoolingUntil, By: er.StartedBy}
	stop := func(step string, err error) error {
		e.Log.Error("tenancy: the erasure stopped", "clinic", clinic.String(), "step", step, "error", err)
		return fmt.Errorf("%w: %s", ErrEraseIncomplete, step)
	}
	for _, p := range plan {
		if er.Done(p.Name) {
			continue
		}
		if err := runEraser(ctx, p, clinic, proof); err != nil {
			return stop(p.Name, err)
		}
		if err := e.Store.FinishStep(ctx, clinic, p.Name); err != nil {
			return stop(p.Name, err)
		}
	}
	if !er.Done(domain.StepStorage) {
		if err := e.Blobs.DeletePrefix(ctx, domain.ClinicPrefix(clinic)); err != nil {
			return stop(domain.StepStorage, err)
		}
		if err := e.Store.FinishStep(ctx, clinic, domain.StepStorage); err != nil {
			return stop(domain.StepStorage, err)
		}
	}
	// The key goes last, and only now: everything it opened is already gone.
	keys, err := e.Store.Keys(ctx, clinic)
	if err != nil {
		return stop(domain.StepKeys, err)
	}
	for _, k := range keys {
		if err := e.Vault.Destroy(ctx, clinic, k.Version); err != nil {
			return stop(domain.StepKeys, err)
		}
	}
	if err := e.Store.FinishErasure(ctx, clinic, who, e.Clock.Now().UTC(), finish); err != nil {
		return stop(domain.StepKeys, err)
	}
	return nil
}

func runEraser(ctx context.Context, p ports.Participant, clinic ids.ID, proof ports.ErasureProof) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the module panicked: %v", r)
		}
	}()
	return p.Eraser.EraseClinic(ctx, clinic, proof)
}

// ResetDemo erases a DEMO clinic's data from every module so the demo starts again. A REAL clinic is refused
// before anything is touched (invariant: a REAL clinic can never be reset). Each module erases with a proof
// of kind DEMO_RESET, which keeps the clinic's own settings; the clinic and its key stay.
func (e *Exit) ResetDemo(ctx context.Context, clinic ids.ID, record func(ctx context.Context, tx db.DBTX) error) error {
	who, err := actor(ctx)
	if err != nil {
		return err
	}
	c, err := e.clinic(ctx, clinic)
	if err != nil {
		return err
	}
	if c.Kind != domain.Demo {
		return ErrRealClinic
	}
	if c.Status == domain.Deleted {
		return ErrWrongState
	}
	plan, err := e.plan()
	if err != nil {
		return err
	}
	proof := ports.ErasureProof{Kind: ports.EraseDemo, Clinic: clinic, By: who}
	for _, p := range plan {
		if err := runEraser(ctx, p, clinic, proof); err != nil {
			e.Log.Error("tenancy: a demo reset stopped", "clinic", clinic.String(), "module", p.Name, "error", err)
			return fmt.Errorf("%w: %s", ErrEraseIncomplete, p.Name)
		}
	}
	if e.Blobs != nil {
		if err := e.Blobs.DeletePrefix(ctx, domain.ClinicPrefix(clinic)); err != nil {
			return fmt.Errorf("%w: %s", ErrEraseIncomplete, domain.StepStorage)
		}
	}
	return e.mapErr(e.Store.MarkReset(ctx, clinic, who, e.Clock.Now().UTC(), record))
}

// ExitView is what the console shows of a clinic's way out.
type ExitView struct {
	Clinic  ids.ID
	Status  domain.Status
	Bundles []domain.ExportBundle
	Erasure *domain.Erasure
	// Missing lists the required modules that are not registered; while it is not empty nothing can be erased.
	Missing []string
	// CanErase is whether the operator could press Erase now.
	CanErase bool
}

// Overview shows a clinic's bundles and erasure.
func (e *Exit) Overview(ctx context.Context, clinic ids.ID) (ExitView, error) {
	if _, err := actor(ctx); err != nil {
		return ExitView{}, err
	}
	c, err := e.clinic(ctx, clinic)
	if err != nil {
		return ExitView{}, err
	}
	v := ExitView{Clinic: clinic, Status: c.Status}
	if v.Bundles, err = e.Store.Bundles(ctx, clinic); err != nil {
		return ExitView{}, err
	}
	if er, ok, err := e.Store.Erasure(ctx, clinic); err != nil {
		return ExitView{}, err
	} else if ok {
		v.Erasure = &er
	}
	have := map[string]bool{}
	for _, p := range e.Participants {
		have[p.Name] = true
	}
	for _, n := range e.Required {
		if !have[n] {
			v.Missing = append(v.Missing, n)
		}
	}
	v.CanErase = v.Erasure != nil && v.Erasure.CanBegin(e.Clock.Now()) && len(v.Missing) == 0 && e.Blobs != nil && c.Status == domain.Archived
	return v, nil
}

// ExitReport is what one run of the exit's jobs did.
type ExitReport struct {
	Archived int
	Expired  int
	Failures int
}

// RunJobs archives the clinics whose 90 days of suspension (for non-payment or closure) are over, and expires
// the bundles nobody confirmed. It needs no operator: no route reaches it. Both are idempotent.
func (e *Exit) RunJobs(ctx context.Context) (ExitReport, error) {
	var rep ExitReport
	now := e.Clock.Now().UTC()
	due, err := e.Store.DueForArchive(ctx, now)
	if err != nil {
		return rep, err
	}
	for _, id := range due {
		_, err := e.Store.Archive(ctx, id, ClockActor, "", true, now, noRecord)
		switch {
		case err == nil:
			rep.Archived++
		case errors.Is(err, ports.ErrCannotChange):
			// reinstated or paid since it was listed: nothing to do
		default:
			e.Log.Error("tenancy: the archive clock failed for a clinic", "clinic", id.String(), "error", err)
			rep.Failures++
		}
	}
	expired, err := e.Store.ExpireBundles(ctx, now)
	if err != nil {
		return rep, err
	}
	for _, b := range expired {
		if e.Blobs == nil {
			continue
		}
		if err := e.Blobs.DeletePrefix(ctx, b.Prefix); err != nil {
			e.Log.Error("tenancy: an expired bundle's objects could not be removed", "bundle", b.ID.String(), "error", err)
			rep.Failures++
			continue
		}
		rep.Expired++
	}
	return rep, nil
}

// whyPartFailed is what is kept and shown about a part that could not be written. A module's own error may carry
// anything (an address, a password in a connection string), so only the exit's own refusals are quoted; the rest
// is in the log, under the request, where the operator who needs it can find it.
func whyPartFailed(err error) string {
	switch {
	case errors.Is(err, domain.ErrPartTooLarge), errors.Is(err, domain.ErrInvalid):
		return err.Error()
	case errors.Is(err, domain.ErrNoBundleStore), errors.Is(err, ports.ErrObjectNotFound):
		return "the object store could not take the part"
	}
	return "the module could not write its part; the server's log says why"
}
