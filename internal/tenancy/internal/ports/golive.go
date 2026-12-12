package ports

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// Errors of going live and of the real-data gate.
var (
	// ErrGateClosed: a REAL clinic cannot open while the real-data gate is closed.
	ErrGateClosed = errors.New("tenancy: the real-data gate is closed")
	// ErrGateStale: the clinics the gate change was confirmed for are not the clinics there are now.
	ErrGateStale = errors.New("tenancy: the clinics waiting to go live changed since the confirmation was asked for")
	// ErrNotPending: the clinic is not in setup, so it cannot go live.
	ErrNotPending = errors.New("tenancy: the clinic is not in setup")
	// ErrNoClinic: there is no such clinic.
	ErrNoClinic = errors.New("tenancy: no such clinic")
)

// Readiness is what a module says about a clinic's setup: the checks it needs passing before the clinic
// opens. It only reads. A module that cannot tell returns an error, which Tenancy shows as UNKNOWN and
// treats as not ready.
type Readiness interface {
	Checks(ctx context.Context, clinic ids.ID) ([]domain.Check, error)
}

// ReadinessSource is a module's readiness, named. The name is the module's, for the console to show.
type ReadinessSource struct {
	Module    string
	Readiness Readiness
}

// GoLiveStore is the console's side of going live: the manual items, the real-data gate and the
// opening itself. Each change is written together with the audit entry that records it (record runs
// inside the same transaction, and its error undoes the change), so an entry exists if and only if the
// action committed.
type GoLiveStore interface {
	// ManualChecks returns the clinic's latest record for each item that has one, with the operator's
	// name.
	ManualChecks(ctx context.Context, clinic ids.ID) ([]domain.ManualCheck, error)
	// RecordManualCheck keeps m as the item's current record and adds it to the history.
	RecordManualCheck(ctx context.Context, m domain.ManualCheck, record func(ctx context.Context, tx db.DBTX) error) error

	// Gate returns the real-data gate. A gate nobody has touched is closed, version 0.
	Gate(ctx context.Context) (domain.Gate, error)
	// PendingRealClinics lists the REAL clinics waiting to go live: the ones opening the gate affects.
	PendingRealClinics(ctx context.Context) ([]domain.ClinicRef, error)
	// SetGate opens or closes the gate and keeps the sign-offs it was opened on in the history. When
	// opening it counts the pending REAL clinics in the same transaction and returns ErrGateStale if
	// the count is not affected. now is the time of the change.
	SetGate(ctx context.Context, open bool, hosting, consent domain.Signoff, by ids.ID, affected int, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Gate, error)

	// Activate opens a clinic that is in setup: its status becomes ACTIVE, the change is added to its
	// history and clinic.activated to the outbox, together. A REAL clinic needs the gate open, read in
	// the same transaction, and a gate closed after the checks were made still stops it. It returns
	// ErrNoClinic, ErrNotPending or ErrGateClosed and changes nothing.
	Activate(ctx context.Context, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) error
}
