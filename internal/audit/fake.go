package audit

import (
	"bytes"
	"context"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Fake is an Audit for other modules' unit tests. It applies the real catalogue and the real
// principal rules, so a test that records a wrong entry fails as production would, but it keeps the
// entries in memory: it has no transaction, so an entry is not undone by a rollback, and no clinic
// isolation.
type Fake struct {
	store *fake.Store
	rec   *app.Recorder
}

var _ Audit = (*Fake)(nil)

// NewFake returns an empty fake.
func NewFake() *Fake {
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{0x42}, crypto.MinKeyBytes))
	if err != nil {
		panic(err) // the key has the required length
	}
	store := &fake.Store{}
	return &Fake{store: store, rec: &app.Recorder{Catalogue: catalogue, Store: store, Hasher: hasher}}
}

// Record implements Audit. The transaction is ignored and may be nil.
func (f *Fake) Record(ctx context.Context, tx db.DBTX, e Entry) error {
	return f.rec.Record(ctx, tx, e)
}

// RecordPlatform implements Audit.
func (f *Fake) RecordPlatform(ctx context.Context, tx db.DBTX, e Entry) error {
	return f.rec.RecordPlatform(ctx, tx, e)
}

// RecordDenied implements Audit.
func (f *Fake) RecordDenied(ctx context.Context, e Entry) error { return f.rec.RecordDenied(ctx, e) }

// FailWith makes every later write fail with err, as a database that is down would. Nil stops it.
func (f *Fake) FailWith(err error) { f.store.FailWith(err) }

// Recorded is one entry the fake accepted.
type Recorded struct {
	Action    string
	Outcome   string // ALLOWED or DENIED
	Clinic    ids.ID
	ActorKind principal.Kind
	ActorID   ids.ID
	Subject   Subject
	Reason    string
	Sections  []string
}

// Recorded returns the entries accepted so far, oldest first.
func (f *Fake) Recorded() []Recorded {
	rows := f.store.Rows()
	out := make([]Recorded, len(rows))
	for i, r := range rows {
		out[i] = Recorded{
			Action: r.Action, Outcome: string(r.Outcome), Clinic: r.Clinic,
			ActorKind: r.ActorKind, ActorID: r.ActorID,
			Subject: Subject{Kind: r.SubjectKind, ID: r.SubjectID},
			Reason:  r.Reason, Sections: r.Sections,
		}
	}
	return out
}
