package audit_test

import (
	"context"
	"errors"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

func TestTheFakeAppliesTheRealRules(t *testing.T) {
	clinic, user, patient := ids.New(), ids.New(), ids.New()
	ctx := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: user, Role: "doctor", Clinic: clinic})

	f := audit.NewFake()
	var a audit.Audit = f

	if err := a.Record(ctx, nil, audit.Entry{Action: audit.ViewerOpened}); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordDenied(ctx, audit.Entry{Action: audit.AnomalyReviewed, Subject: audit.Subject{Kind: "anomaly", ID: patient}}); err != nil {
		t.Fatal(err)
	}
	got := f.Recorded()
	if len(got) != 2 || got[0].Action != "audit.viewer.opened" || got[0].Outcome != "ALLOWED" || got[0].Clinic != clinic || got[0].ActorID != user {
		t.Fatalf("first entry: %+v", got)
	}
	if got[1].Outcome != "DENIED" || got[1].Subject.ID != patient {
		t.Errorf("second entry: %+v", got[1])
	}

	// The same refusals as production.
	if err := a.Record(ctx, nil, audit.Entry{}); !errors.Is(err, audit.ErrUnknownAction) {
		t.Errorf("the zero key: %v", err)
	}
	if err := a.Record(ctx, nil, audit.Entry{Action: audit.AnomalyReviewed}); !errors.Is(err, audit.ErrSubjectRequired) {
		t.Errorf("a missing subject: %v", err)
	}
	if err := a.Record(context.Background(), nil, audit.Entry{Action: audit.ViewerOpened}); !errors.Is(err, audit.ErrNoPrincipal) {
		t.Errorf("no principal: %v", err)
	}
	if n := len(f.Recorded()); n != 2 {
		t.Errorf("refused entries were kept: %d recorded", n)
	}

	boom := errors.New("down")
	f.FailWith(boom)
	if err := a.Record(ctx, nil, audit.Entry{Action: audit.ViewerOpened}); !errors.Is(err, boom) {
		t.Errorf("a failing store: %v", err)
	}
}

func TestNewRefusesMissingDeps(t *testing.T) {
	if _, err := audit.New(audit.Deps{}); err == nil {
		t.Error("New accepted no pool")
	}
}

func TestRecordPlatformWritesOnlyTheOperatorsOwnEntries(t *testing.T) {
	operator, clinic, session := ids.New(), ids.New(), ids.New()
	op := principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: operator, Role: "operator", SessionID: session})
	f := audit.NewFake()
	var a audit.Audit = f

	if err := a.RecordPlatform(op, nil, audit.Entry{Action: audit.TenancyClinicCreateRequested, Subject: audit.Subject{Kind: "clinic", ID: clinic}}); err != nil {
		t.Fatal(err)
	}
	got := f.Recorded()
	if len(got) != 1 || got[0].Action != "tenancy.clinic.create_requested" || got[0].ActorKind != principal.Platform ||
		got[0].ActorID != operator || !got[0].Clinic.IsZero() || got[0].Subject.ID != clinic {
		t.Fatalf("entry: %+v", got)
	}

	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Role: "admin", Clinic: clinic})
	for name, tc := range map[string]struct {
		ctx   context.Context
		entry audit.Entry
		want  error
	}{
		"a staff member":              {staff, audit.Entry{Action: audit.TenancyConsoleLoginSucceeded, Subject: audit.Subject{Kind: "session", ID: session}}, audit.ErrNotPlatform},
		"an operator inside a clinic": {principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: operator, Clinic: clinic}), audit.Entry{Action: audit.TenancyConsoleLoginSucceeded, Subject: audit.Subject{Kind: "session", ID: session}}, audit.ErrNotPlatform},
		"no principal":                {context.Background(), audit.Entry{Action: audit.TenancyConsoleLoginSucceeded, Subject: audit.Subject{Kind: "session", ID: session}}, audit.ErrNoPrincipal},
		"a clinic action":             {op, audit.Entry{Action: audit.ViewerOpened}, audit.ErrNotPlatform},
		"no subject":                  {op, audit.Entry{Action: audit.TenancyClinicSetupRun}, audit.ErrSubjectRequired},
		"the zero key":                {op, audit.Entry{}, audit.ErrUnknownAction},
	} {
		if err := a.RecordPlatform(tc.ctx, nil, tc.entry); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	// The ordinary Record still needs a clinic: a platform entry cannot leak into a clinic's chain.
	if err := a.Record(op, nil, audit.Entry{Action: audit.TenancyConsoleLoginSucceeded, Subject: audit.Subject{Kind: "session", ID: session}}); !errors.Is(err, audit.ErrNoClinic) {
		t.Errorf("Record for the operator: err = %v, want ErrNoClinic", err)
	}
	if n := len(f.Recorded()); n != 1 {
		t.Errorf("%d entries kept, want only the first", n)
	}
}
