package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

var (
	cat = domain.NewCatalogue()

	pageOpened = cat.Define("records", "patient_page.opened", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical,
		Subjects: []string{"patient"}, SubjectRequired: true,
		Sections: []string{"summary", "notes"},
	})
	breakGlass = cat.Define("records", "break_glass.used", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical, Reason: domain.ReasonRequired,
		Subjects: []string{"patient"}, SubjectRequired: true,
	})
	loginFailed = cat.Define("identity", "login.failed", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
	})
	other = domain.NewCatalogue().Define("audit", "viewer.opened", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical,
	})

	clinic  = ids.MustParse("0192f3a0-0000-7000-8000-000000000001")
	doctor  = ids.MustParse("0192f3a0-0000-7000-8000-0000000000d1")
	patient = ids.MustParse("0192f3a0-0000-7000-8000-0000000000a1")
)

type fixture struct {
	rec   *app.Recorder
	store *fake.Store
	logs  *bytes.Buffer
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	store := &fake.Store{}
	logs := &bytes.Buffer{}
	return fixture{
		rec:   &app.Recorder{Catalogue: cat, Store: store, Hasher: hasher, Log: slog.New(slog.NewTextHandler(logs, nil))},
		store: store,
		logs:  logs,
	}
}

func staff() principal.Principal {
	return principal.Principal{
		Kind: principal.Staff, ID: doctor, Role: "doctor", Clinic: clinic,
		SessionID: ids.MustParse("0192f3a0-0000-7000-8000-0000000000e1"),
	}
}

func ctxOf(p principal.Principal) context.Context {
	ctx := principal.With(context.Background(), p)
	return principal.WithRequest(ctx, principal.Request{
		ID: ids.MustParse("0192f3a0-0000-7000-8000-0000000000f1"), IP: "41.90.1.2", UserAgent: "Mozilla/5.0",
	})
}

func open(sections ...string) domain.Entry {
	return domain.Entry{Action: pageOpened, Subject: domain.Subject{Kind: "patient", ID: patient}, Sections: sections}
}

func TestRecordTakesWhoAndWhereFromTheContext(t *testing.T) {
	f := newFixture(t)
	if err := f.rec.Record(ctxOf(staff()), nil, open("summary")); err != nil {
		t.Fatal(err)
	}
	writes := f.store.Writes()
	if len(writes) != 1 || writes[0].Own || writes[0].BestEffort {
		t.Fatalf("want one write in the caller's transaction, got %+v", writes)
	}
	r := writes[0].Row
	if r.Clinic != clinic || r.ActorKind != principal.Staff || r.ActorID != doctor || r.ActorRole != "doctor" {
		t.Errorf("actor and clinic must come from the principal, got %+v", r)
	}
	if r.Action != "records.patient_page.opened" || r.Category != domain.Access || r.Outcome != domain.Allowed || r.Retention != domain.RetainClinical {
		t.Errorf("the catalogue decides action, category and retention, got %+v", r)
	}
	if r.SubjectKind != "patient" || r.SubjectID != patient || len(r.Sections) != 1 || r.Sections[0] != "summary" {
		t.Errorf("subject and sections not carried, got %+v", r)
	}
	if r.RequestID.IsZero() || r.SessionID.IsZero() {
		t.Errorf("request and session ids not carried, got %+v", r)
	}
}

func TestIPAndDeviceAreStoredOnlyAsKeyedHashes(t *testing.T) {
	f := newFixture(t)
	if err := f.rec.Record(ctxOf(staff()), nil, open()); err != nil {
		t.Fatal(err)
	}
	r := f.store.Rows()[0]
	if len(r.IPHash) != 32 || len(r.UAHash) != 32 {
		t.Fatalf("want 32-byte hashes, got %d and %d", len(r.IPHash), len(r.UAHash))
	}
	if bytes.Contains(r.IPHash, []byte("41.90")) || bytes.Equal(r.IPHash, r.UAHash) {
		t.Error("hashes look wrong")
	}

	// Without a request in the context there is nothing to hash, and nothing is stored.
	f = newFixture(t)
	if err := f.rec.Record(principal.With(context.Background(), staff()), nil, open()); err != nil {
		t.Fatal(err)
	}
	r = f.store.Rows()[0]
	if r.IPHash != nil || r.UAHash != nil || !r.RequestID.IsZero() {
		t.Errorf("no request, so no request data: %+v", r)
	}
}

func TestRecordRefusesWhatTheCatalogueRefuses(t *testing.T) {
	tests := []struct {
		name  string
		entry domain.Entry
		want  error
	}{
		{"the zero key", domain.Entry{}, domain.ErrUnknownAction},
		{"a key from another catalogue", domain.Entry{Action: other}, domain.ErrUnknownAction},
		{"no subject where one is needed", domain.Entry{Action: pageOpened}, domain.ErrSubjectRequired},
		{"a subject of the wrong kind", domain.Entry{Action: pageOpened, Subject: domain.Subject{Kind: "consult", ID: patient}}, domain.ErrSubjectNotAllowed},
		{"a section the action does not list", open("billing"), domain.ErrSectionNotAllowed},
		{"a reason where none is allowed", domain.Entry{Action: pageOpened, Subject: open().Subject, Reason: "checking"}, domain.ErrReasonNotAllowed},
		{"no reason where one is required", domain.Entry{Action: breakGlass, Subject: open().Subject}, domain.ErrReasonRequired},
		{"a reason with a phone number", domain.Entry{Action: breakGlass, Subject: open().Subject, Reason: "call 0712345678"}, domain.ErrReasonPersonalData},
		{"a reason that is too long", domain.Entry{Action: breakGlass, Subject: open().Subject, Reason: strings.Repeat("a", 201)}, domain.ErrReasonTooLong},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.rec.Record(ctxOf(staff()), nil, tc.entry); !errors.Is(err, tc.want) {
				t.Errorf("Record = %v, want %v", err, tc.want)
			}
			if err := f.rec.RecordDenied(ctxOf(staff()), tc.entry); !errors.Is(err, tc.want) {
				t.Errorf("RecordDenied = %v, want %v", err, tc.want)
			}
			if n := len(f.store.Writes()); n != 0 {
				t.Errorf("a refused entry must not be written, %d writes", n)
			}
		})
	}
}

func TestAReasonIsKeptWhereRequired(t *testing.T) {
	f := newFixture(t)
	e := domain.Entry{Action: breakGlass, Subject: open().Subject, Reason: "patient collapsed in waiting room"}
	if err := f.rec.Record(ctxOf(staff()), nil, e); err != nil {
		t.Fatal(err)
	}
	if got := f.store.Rows()[0].Reason; got != e.Reason {
		t.Errorf("reason = %q", got)
	}
}

func TestPrincipalRules(t *testing.T) {
	sys := principal.Principal{Kind: principal.System, Clinic: clinic}
	support := principal.Principal{Kind: principal.Support, ID: doctor, Clinic: clinic}
	supportWithGrant := support
	supportWithGrant.GrantID = ids.MustParse("0192f3a0-0000-7000-8000-0000000000b1")

	tests := []struct {
		name string
		ctx  context.Context
		want error // nil means it must be accepted
	}{
		{"no principal", context.Background(), app.ErrNoPrincipal},
		{"unknown kind", ctxOf(principal.Principal{Kind: "ROBOT", ID: doctor, Clinic: clinic}), app.ErrBadPrincipal},
		{"no clinic", ctxOf(principal.Principal{Kind: principal.Staff, ID: doctor}), app.ErrNoClinic},
		{"staff without an id", ctxOf(principal.Principal{Kind: principal.Staff, Clinic: clinic}), app.ErrBadPrincipal},
		{"support without a grant", ctxOf(support), app.ErrBadPrincipal},
		{"a role that is not a code", ctxOf(principal.Principal{Kind: principal.Staff, ID: doctor, Clinic: clinic, Role: "Dr. Njeri Wanjiku"}), app.ErrBadPrincipal},
		{"a system job needs no id", ctxOf(sys), nil},
		{"support with a grant", ctxOf(supportWithGrant), nil},
		{"a patient", ctxOf(principal.Principal{Kind: principal.Patient, ID: patient, Clinic: clinic}), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			e := domain.Entry{Action: loginFailed}
			err := f.rec.Record(tc.ctx, nil, e)
			if !errors.Is(err, tc.want) {
				t.Errorf("Record = %v, want %v", err, tc.want)
			}
			wantWrites := 0
			if tc.want == nil {
				wantWrites = 1
			}
			if n := len(f.store.Writes()); n != wantWrites {
				t.Errorf("%d writes, want %d", n, wantWrites)
			}
		})
	}
}

func TestFailClosedForEveryCategoryButSecurity(t *testing.T) {
	boom := errors.New("database down")

	f := newFixture(t)
	f.store.FailWith(boom)
	if err := f.rec.Record(ctxOf(staff()), nil, open()); !errors.Is(err, boom) {
		t.Errorf("an ACCESS entry that cannot be written must fail the request, got %v", err)
	}
	if err := f.rec.RecordDenied(ctxOf(staff()), open()); !errors.Is(err, boom) {
		t.Errorf("so must a denied ACCESS entry, got %v", err)
	}
}

func TestSecurityEntriesAreBestEffort(t *testing.T) {
	f := newFixture(t)
	if err := f.rec.Record(ctxOf(staff()), nil, domain.Entry{Action: loginFailed}); err != nil {
		t.Fatal(err)
	}
	if w := f.store.Writes(); len(w) != 1 || !w[0].BestEffort {
		t.Fatalf("a SECURITY entry must be written under a savepoint, got %+v", w)
	}

	f = newFixture(t)
	f.store.FailWith(errors.New("database down"))
	if err := f.rec.Record(ctxOf(staff()), nil, domain.Entry{Action: loginFailed}); err != nil {
		t.Errorf("a SECURITY entry that cannot be written must not fail the request, got %v", err)
	}
	if err := f.rec.RecordDenied(ctxOf(staff()), domain.Entry{Action: loginFailed}); err != nil {
		t.Errorf("nor a denied one, got %v", err)
	}
	logged := f.logs.String()
	if !strings.Contains(logged, "audit write failed") || !strings.Contains(logged, "identity.login.failed") {
		t.Errorf("the failure must be logged with the action, got %q", logged)
	}
	if strings.Contains(logged, doctor.String()) {
		t.Errorf("the log must not name the actor, got %q", logged)
	}
}

func TestRecordDeniedWritesOnItsOwnConnection(t *testing.T) {
	f := newFixture(t)
	if err := f.rec.RecordDenied(ctxOf(staff()), open()); err != nil {
		t.Fatal(err)
	}
	w := f.store.Writes()
	if len(w) != 1 || !w[0].Own || w[0].Row.Outcome != domain.Denied {
		t.Fatalf("want one DENIED entry on its own connection, got %+v", w)
	}
}

func TestTheStoreNeverSeesACallersSections(t *testing.T) {
	f := newFixture(t)
	sections := []string{"summary"}
	if err := f.rec.Record(ctxOf(staff()), nil, open(sections...)); err != nil {
		t.Fatal(err)
	}
	sections[0] = "notes"
	if got := f.store.Rows()[0].Sections[0]; got != "summary" {
		t.Errorf("the stored sections changed with the caller's slice: %q", got)
	}
}
