package wiring_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are where Identity and Audit meet, which neither can test alone: every refusal of
// Identity's Authz must be something the audit catalogue accepts, and must land in the trail as the
// design says (AU3: every Authz refusal as DENIED).

func TestEveryRefusalIsSomethingAuditAccepts(t *testing.T) {
	a := audit.NewFake()
	ctx := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: ids.New(), Role: "admin"})

	// Every kind of resource Identity can be asked about is a subject the audit action allows...
	for _, kind := range identity.ResourceKinds() {
		err := a.RecordDenied(ctx, audit.Entry{
			Action:  audit.IdentityAuthzRefused,
			Subject: audit.Subject{Kind: string(kind), ID: ids.New()},
			Reason:  "consult.clinical.read",
		})
		if err != nil {
			t.Errorf("audit refuses the resource kind %q that Identity uses: %v", kind, err)
		}
	}
	// ...and audit allows no other, so the two lists are the same list.
	for _, kind := range []string{"report", "everything", "Clinic", ""} {
		err := a.RecordDenied(ctx, audit.Entry{
			Action:  audit.IdentityAuthzRefused,
			Subject: audit.Subject{Kind: kind, ID: ids.New()},
			Reason:  "consult.clinical.read",
		})
		if err == nil {
			t.Errorf("audit accepts the subject kind %q, which Identity has no resource of: the lists have drifted", kind)
		}
	}

	// Every permission name passes the audit reason rules (no digits, no contact details).
	for _, p := range identity.Permissions() {
		if err := a.RecordDenied(ctx, audit.Entry{Action: audit.IdentityAuthzRefused, Reason: p.String()}); err != nil {
			t.Errorf("audit refuses the permission name %q as a reason: %v", p, err)
		}
	}
	if err := a.RecordDenied(ctx, audit.Entry{Action: audit.IdentityAuthzRefused, Reason: "unknown"}); err != nil {
		t.Errorf("audit refuses the reason Identity uses for an unknown permission: %v", err)
	}
}

func TestARefusedRequestIsInTheAuditTrail(t *testing.T) {
	a := audit.NewFake()
	mod, err := wiring.Identity(wiring.IdentityDeps{Audit: a, Clock: clock.NewFake(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))})
	if err != nil {
		t.Fatal(err)
	}

	clinic, user, consult := ids.New(), ids.New(), ids.New()
	ctx := identity.WithActor(context.Background(), identity.Actor{
		Kind: principal.Staff, ID: user, Clinic: clinic, SessionID: ids.New(), Roles: []identity.Role{identity.RoleReception},
	})
	read, _ := identity.LookupPermission("consult.clinical.read")

	err = mod.Authz().Can(ctx, read, identity.Resource{Kind: identity.KindConsult, ID: consult, Clinic: clinic})
	if !errors.Is(err, identity.ErrForbidden) {
		t.Fatalf("got %v, want ErrForbidden", err)
	}

	rec := a.Recorded()
	if len(rec) != 1 {
		t.Fatalf("%d entries recorded, want 1: %+v", len(rec), rec)
	}
	got := rec[0]
	if got.Action != "identity.authz.refused" || got.Outcome != "DENIED" || got.Clinic != clinic ||
		got.ActorKind != principal.Staff || got.ActorID != user || got.Reason != "consult.clinical.read" ||
		got.Subject.Kind != "consult" || got.Subject.ID != consult {
		t.Errorf("recorded %+v", got)
	}

	// Allowing writes nothing here: the module's own Record call does that, in its transaction.
	owner := identity.WithActor(context.Background(), identity.Actor{
		Kind: principal.Staff, ID: user, Clinic: clinic, SessionID: ids.New(), Roles: []identity.Role{identity.RoleOwner},
	})
	insights, _ := identity.LookupPermission("clinic.insights.view")
	if err := mod.Authz().Can(owner, insights, identity.Resource{Kind: identity.KindClinic, Clinic: clinic}); err != nil {
		t.Fatal(err)
	}
	if len(a.Recorded()) != 1 {
		t.Error("an allowed request must not write a refusal")
	}

	// A refusal about something with no id (the clinic in general) is still recorded, with no subject.
	_ = mod.Authz().Can(ctx, read, identity.Resource{Kind: identity.KindClinic, Clinic: clinic})
	rec = a.Recorded()
	if len(rec) != 2 || rec[1].Subject.Kind != "" {
		t.Errorf("a refusal without a resource id: %+v", rec)
	}
}

func TestARefusalStandsWhenTheTrailIsDown(t *testing.T) {
	a := audit.NewFake()
	a.FailWith(errors.New("database is down"))
	mod, err := wiring.Identity(wiring.IdentityDeps{Audit: a})
	if err != nil {
		t.Fatal(err)
	}
	clinic := ids.New()
	ctx := identity.WithActor(context.Background(), identity.Actor{
		Kind: principal.Staff, ID: ids.New(), Clinic: clinic, SessionID: ids.New(), Roles: []identity.Role{identity.RoleReception},
	})
	read, _ := identity.LookupPermission("consult.clinical.read")
	if err := mod.Authz().Can(ctx, read, identity.Resource{Kind: identity.KindConsult, ID: ids.New(), Clinic: clinic}); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("got %v, want ErrForbidden although the trail could not be written", err)
	}
	// Audit logs the write that failed (a SECURITY entry is best effort); the answer does not change.
	if len(a.Recorded()) != 0 {
		t.Error("the fake should hold nothing while it is failing")
	}
}

func TestThePlatformOperatorsRefusalsCannotBeWrittenYet(t *testing.T) {
	// The audit module writes only inside a clinic until the console's own write path exists
	// (Audit S2), so a refusal of the platform operator cannot be recorded. It is still a refusal.
	a := audit.NewFake()
	var logs bytes.Buffer
	mod, _ := wiring.Identity(wiring.IdentityDeps{Audit: a, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	ctx := identity.WithActor(context.Background(), identity.Actor{Kind: principal.Platform, ID: ids.New(), SessionID: ids.New()})
	read, _ := identity.LookupPermission("consult.clinical.read")
	if err := mod.Authz().Can(ctx, read, identity.Resource{Kind: identity.KindConsult, ID: ids.New()}); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("got %v, want ErrForbidden", err)
	}
	if len(a.Recorded()) != 0 {
		t.Error("nothing should have been recorded")
	}
	if !strings.Contains(logs.String(), "could not record a refusal") {
		t.Error("the failure to record must be logged")
	}
}
