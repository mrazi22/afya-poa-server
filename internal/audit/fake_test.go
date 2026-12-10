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
