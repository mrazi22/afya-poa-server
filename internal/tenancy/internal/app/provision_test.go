package app_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

func TestCreatingAClinicRunsEveryStepOnce(t *testing.T) {
	r := newRig(t)
	in := form("mercy-clinic")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || !res.Done || res.Failed != nil || res.Slug != "mercy-clinic" || res.Clinic != in.ID {
		t.Fatalf("result = %+v", res)
	}
	for _, s := range res.Steps {
		if s.Status != domain.StepDone {
			t.Errorf("step %s is %s", s.Step, s.Status)
		}
	}
	if len(res.Steps) != len(domain.Steps) {
		t.Errorf("%d steps, want %d", len(res.Steps), len(domain.Steps))
	}

	c, _, _ := r.store.Find(context.Background(), in.ID)
	if c.Status != domain.PendingSetup {
		t.Errorf("a new clinic is %s, want PENDING_SETUP", c.Status)
	}
	if c.OwnerEmail != "" {
		t.Error("the owner's address was kept after the invitation was sent")
	}
	if r.vault.Makes() != 1 {
		t.Errorf("%d keys made, want 1", r.vault.Makes())
	}
	k, err := r.reg.CurrentKey(context.Background(), in.ID)
	if err != nil || k.Version != 1 || len(k.Material) != app.KeySize {
		t.Errorf("current key = %v, %v", k, err)
	}
	asked := r.ident.Asked()
	if len(asked) != 1 || asked[0].OwnerEmail != "owner@mercy.example" || asked[0].Slug != "mercy-clinic" || asked[0].Clinic != in.ID {
		t.Errorf("Identity was asked %+v", asked)
	}
	events := r.store.Events()
	if len(events) != 1 || events[0].Type != "clinic.created" || events[0].Payload.ClinicID != in.ID ||
		events[0].Payload.Slug != "mercy-clinic" || events[0].Payload.Kind != domain.Real || events[0].Payload.Country != "KE" {
		t.Errorf("events = %+v", events)
	}
	h := r.store.History()
	if len(h) != 1 || h[0].To != domain.PendingSetup || h[0].Actor != "platform:"+r.op.ID.String() {
		t.Errorf("history = %+v", h)
	}
}

func TestOnlyThePlatformOperatorMayCreateOrRunASaga(t *testing.T) {
	r := newRig(t)
	someone := ids.New()
	contexts := map[string]context.Context{
		"nobody":              context.Background(),
		"staff":               principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: someone, Clinic: ids.New()}),
		"patient":             principal.With(context.Background(), principal.Principal{Kind: principal.Patient, ID: someone}),
		"support":             principal.With(context.Background(), principal.Principal{Kind: principal.Support, ID: someone, GrantID: ids.New()}),
		"system job":          principal.With(context.Background(), principal.Principal{Kind: principal.System}),
		"operator with no id": principal.With(context.Background(), principal.Principal{Kind: principal.Platform}),
	}
	id := r.create(t, "already-there")
	for name, ctx := range contexts {
		in := form("not-created-" + name[:3])
		if _, err := r.prov.CreateClinic(ctx, in); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("%s: CreateClinic err = %v, want ErrNotAllowed", name, err)
		}
		if _, ok, _ := r.store.Find(context.Background(), in.ID); ok {
			t.Errorf("%s: a clinic was created", name)
		}
		if _, err := r.prov.Provision(ctx, id); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("%s: Provision err = %v, want ErrNotAllowed", name, err)
		}
		if _, err := r.prov.Status(ctx, id); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("%s: Status err = %v, want ErrNotAllowed", name, err)
		}
	}
}

func TestAnInvalidFormCreatesNothingAndSaysEverythingWrong(t *testing.T) {
	r := newRig(t)
	in := form("Bad Slug")
	in.LegalName, in.OwnerEmail = "", "nope"
	_, err := r.prov.CreateClinic(r.operator(), in)
	var v *domain.ValidationError
	if !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &v) || len(v.Fields) < 3 {
		t.Fatalf("err = %v", err)
	}
	if r.vault.Makes() != 0 || len(r.ident.Asked()) != 0 || len(r.store.History()) != 0 {
		t.Error("something ran for an invalid form")
	}
}

func TestPressingCreateTwiceMakesOneClinic(t *testing.T) {
	r := newRig(t)
	in := form("mercy-clinic")
	first, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || !first.Created {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || second.Created || !second.Done {
		t.Fatalf("second: %+v %v", second, err)
	}
	if r.vault.Makes() != 1 || r.ident.Organisations() != 1 || len(r.ident.Asked()) != 1 {
		t.Errorf("the second press repeated work: keys %d, organisations %d, asks %d", r.vault.Makes(), r.ident.Organisations(), len(r.ident.Asked()))
	}
	if len(r.store.Events()) != 1 || len(r.store.History()) != 1 {
		t.Errorf("events %d, history %d, want one of each", len(r.store.Events()), len(r.store.History()))
	}
}

func TestAnIdIsNotReusedForAnotherClinicAndAnAddressIsNotShared(t *testing.T) {
	r := newRig(t)
	first := form("mercy-clinic")
	if _, err := r.prov.CreateClinic(r.operator(), first); err != nil {
		t.Fatal(err)
	}

	other := first
	other.Slug = "another-name"
	if _, err := r.prov.CreateClinic(r.operator(), other); !errors.Is(err, ports.ErrIdempotencyMismatch) {
		t.Errorf("same id, other address: err = %v, want a mismatch", err)
	}

	clash := form("mercy-clinic")
	if _, err := r.prov.CreateClinic(r.operator(), clash); !errors.Is(err, domain.ErrSlugTaken) {
		t.Errorf("same address, other id: err = %v, want ErrSlugTaken", err)
	}
	if _, ok, _ := r.store.Find(context.Background(), clash.ID); ok {
		t.Error("the clinic with a taken address exists")
	}

	reserved := form("console")
	if _, err := r.prov.CreateClinic(r.operator(), reserved); !errors.Is(err, domain.ErrSlugReserved) {
		t.Errorf("reserved address: err = %v, want ErrSlugReserved", err)
	}
	if r.vault.Makes() != 1 {
		t.Errorf("%d keys made for refused clinics", r.vault.Makes()-1)
	}
}

func TestAStepThatFailsStopsTheRunAndCanBeRepeated(t *testing.T) {
	r := newRig(t)
	r.vault.Fail(fake.ErrDown)
	in := form("mercy-clinic")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil {
		t.Fatalf("a failed step is in the result, not an error: %v", err)
	}
	if res.Done || res.Failed == nil || res.Failed.Step != domain.StepKey || !strings.Contains(res.Failed.Message, "down") {
		t.Fatalf("result = %+v", res)
	}
	if len(r.ident.Asked()) != 0 {
		t.Error("a later step ran after one failed")
	}
	c, _, _ := r.store.Find(context.Background(), in.ID)
	if c.Status != domain.PendingSetup {
		t.Errorf("status %s", c.Status)
	}
	byStep := map[domain.Step]domain.StepState{}
	for _, s := range res.Steps {
		byStep[s.Step] = s
	}
	if k := byStep[domain.StepKey]; k.Status != domain.StepFailed || k.Attempts != 1 || k.LastError == "" {
		t.Errorf("key step = %+v", k)
	}
	if byStep[domain.StepRegistry].Status != domain.StepDone || byStep[domain.StepIdentity].Status != domain.StepPending {
		t.Errorf("steps = %+v", res.Steps)
	}

	// Still down: a retry fails the same way and counts the attempt.
	res, err = r.prov.Provision(r.operator(), in.ID)
	if err != nil || res.Failed == nil {
		t.Fatalf("retry while down: %+v %v", res, err)
	}
	for _, s := range res.Steps {
		if s.Step == domain.StepKey && s.Attempts != 2 {
			t.Errorf("attempts = %d, want 2", s.Attempts)
		}
	}

	// Back up: the retry finishes the run, once.
	r.vault.Fail(nil)
	res, err = r.prov.Provision(r.operator(), in.ID)
	if err != nil || !res.Done || res.Failed != nil {
		t.Fatalf("retry: %+v %v", res, err)
	}
	for _, s := range res.Steps {
		if s.Status == domain.StepDone && s.LastError != "" {
			t.Errorf("step %s is done and still shows an error: %q", s.Step, s.LastError)
		}
	}
	if r.vault.Makes() != 1 || r.ident.Organisations() != 1 || len(r.store.Events()) != 1 {
		t.Errorf("keys %d, organisations %d, events %d", r.vault.Makes(), r.ident.Organisations(), len(r.store.Events()))
	}
}

func TestAnIdentityFailureLeavesTheKeyAndHoldsBackTheAnnouncement(t *testing.T) {
	r := newRig(t)
	r.ident.Fail(fake.ErrDown)
	in := form("mercy-clinic")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || res.Failed == nil || res.Failed.Step != domain.StepIdentity {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if _, err := r.reg.CurrentKey(context.Background(), in.ID); err != nil {
		t.Errorf("the key made before the failure is not usable: %v", err)
	}
	if len(r.store.Events()) != 0 {
		t.Error("clinic.created was raised before the clinic was set up")
	}
	c, _, _ := r.store.Find(context.Background(), in.ID)
	if c.OwnerEmail == "" {
		t.Error("the owner's address was cleared before the invitation was sent, so a retry could not send it")
	}
	r.ident.Fail(nil)
	if res, err = r.prov.Provision(r.operator(), in.ID); err != nil || !res.Done {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if asked := r.ident.Asked(); len(asked) != 2 || asked[1].OwnerEmail != "owner@mercy.example" {
		t.Errorf("the retry asked %+v", asked)
	}
	if len(r.store.Events()) != 1 {
		t.Errorf("%d events", len(r.store.Events()))
	}
}

func TestAKeyMadeBeforeTheStoreFailedIsNotMadeAgain(t *testing.T) {
	r := newRig(t)
	r.store.Break("FinishKey", fake.ErrDown)
	in := form("mercy-clinic")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || res.Failed == nil || res.Failed.Step != domain.StepKey {
		t.Fatalf("result = %+v, %v", res, err)
	}
	r.store.Break("FinishKey", nil)
	if res, err = r.prov.Provision(r.operator(), in.ID); err != nil || !res.Done {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if r.vault.Makes() != 1 {
		t.Errorf("%d keys were made; the second would have made the first unreadable", r.vault.Makes())
	}
}

func TestAFailureMessageIsCutAndNeverCarriesAKey(t *testing.T) {
	r := newRig(t)
	r.vault.Fail(errors.New(strings.Repeat("the secrets store said no. ", 100)))
	res, err := r.prov.CreateClinic(r.operator(), form("mercy-clinic"))
	if err != nil || res.Failed == nil {
		t.Fatalf("%+v %v", res, err)
	}
	if len(res.Failed.Message) > domain.MaxStepError {
		t.Errorf("message is %d bytes", len(res.Failed.Message))
	}
	for _, s := range res.Steps {
		if len(s.LastError) > domain.MaxStepError {
			t.Errorf("step %s keeps %d bytes", s.Step, len(s.LastError))
		}
	}
}

func TestFailingToRecordAFailureIsAnError(t *testing.T) {
	r := newRig(t)
	r.vault.Fail(fake.ErrDown)
	r.store.Break("Fail", errors.New("the database is gone"))
	if _, err := r.prov.CreateClinic(r.operator(), form("mercy-clinic")); err == nil {
		t.Error("a failure that could not be recorded was reported as an ordinary failed step")
	}
}

func TestRunningAFinishedSagaAgainChangesNothingWhateverTheStatus(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	r.store.SetStatus(id, domain.Active, "")
	res, err := r.prov.Provision(r.operator(), id)
	if err != nil || !res.Done || res.Created {
		t.Fatalf("%+v %v", res, err)
	}
	if r.vault.Makes() != 1 || len(r.ident.Asked()) != 1 || len(r.store.Events()) != 1 {
		t.Error("a finished saga repeated work")
	}
}

func TestAMissingStepIsNotRunBehindTheBackOfAClinicThatHasMovedOn(t *testing.T) {
	r := newRig(t)
	in := form("mercy-clinic")
	r.vault.Fail(fake.ErrDown)
	if _, err := r.prov.CreateClinic(r.operator(), in); err != nil {
		t.Fatal(err)
	}
	r.store.SetStatus(in.ID, domain.Active, "")
	r.vault.Fail(nil)
	if _, err := r.prov.Provision(r.operator(), in.ID); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("err = %v, want ErrWrongState", err)
	}
	if r.vault.Makes() != 0 {
		t.Error("a step ran for a clinic that is no longer pending")
	}
}

func TestStatusReadsWithoutRunningAnything(t *testing.T) {
	r := newRig(t)
	in := form("mercy-clinic")
	r.vault.Fail(fake.ErrDown)
	if _, err := r.prov.CreateClinic(r.operator(), in); err != nil {
		t.Fatal(err)
	}
	r.vault.Fail(nil)
	res, err := r.prov.Status(r.operator(), in.ID)
	if err != nil || res.Done || res.Slug != "mercy-clinic" {
		t.Fatalf("%+v %v", res, err)
	}
	if r.vault.Makes() != 0 {
		t.Error("Status ran a step")
	}
	if _, err := r.prov.Status(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown clinic: err = %v", err)
	}
	if _, err := r.prov.Provision(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown clinic: err = %v", err)
	}
}

func TestAProvisionerNeedsItsNeighbours(t *testing.T) {
	for name, p := range map[string]*app.Provisioner{
		"no store":    {Vault: fake.NewVault(), Identity: fake.NewIdentity()},
		"no vault":    {Console: fake.NewStore(nil), Identity: fake.NewIdentity()},
		"no identity": {Console: fake.NewStore(nil), Vault: fake.NewVault()},
	} {
		if _, err := app.NewProvisioner(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTheOwnersLinkIsInTheAnswerOnceAndIsNeverKept(t *testing.T) {
	r := newRig(t)
	in := form("mercy-link")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || res.OwnerInvitation == nil || res.OwnerInvitation.Link == "" || res.OwnerInvitation.ExpiresAt.IsZero() {
		t.Fatalf("CreateClinic = %+v, %v", res, err)
	}
	// Pressing Create again finds the work done: no second link, and nothing was asked of Identity.
	again, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || !again.Done || again.OwnerInvitation != nil || len(r.ident.Asked()) != 1 {
		t.Errorf("repeat = %+v, %v; Identity asked %d times", again, err, len(r.ident.Asked()))
	}
	if st, err := r.prov.Status(r.operator(), in.ID); err != nil || st.OwnerInvitation != nil {
		t.Errorf("Status shows a link: %+v, %v", st, err)
	}

	// A link made in a run that then failed at a later step is still in the answer: it exists nowhere else.
	r2 := newRig(t)
	r2.store.Break("FinishIdentity", errors.New("the database went away"))
	in2 := form("mercy-late")
	res2, err := r2.prov.CreateClinic(r2.operator(), in2)
	if err != nil || res2.Failed == nil || res2.Failed.Step != domain.StepIdentity || res2.OwnerInvitation == nil {
		t.Fatalf("a failure after the identity step: %+v, %v", res2, err)
	}
}

func TestAnOwnerWhoHasJoinedGetsNoLink(t *testing.T) {
	r := newRig(t)
	in := form("mercy-joined")
	r.ident.SetOwner(in.ID, ports.OwnerState{Status: ports.OwnerJoined})
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || !res.Done || res.OwnerInvitation != nil {
		t.Errorf("CreateClinic = %+v, %v", res, err)
	}
}

func TestAFreshLinkAndTheOwnersStateAreForTheOperatorAndAClinicThatIsThere(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-fresh")
	inv, err := r.prov.ReissueOwnerInvitation(r.operator(), id)
	if err != nil || inv.Link == "" {
		t.Fatalf("ReissueOwnerInvitation = %+v, %v", inv, err)
	}
	if got := r.ident.Reissued(); len(got) != 1 || got[0].Clinic != id || got[0].Slug != "mercy-fresh" || got[0].DisplayName != "Mercy Clinic" {
		t.Errorf("Identity was asked %+v", got)
	}
	r.ident.SetOwner(id, ports.OwnerState{Status: ports.OwnerJoined, At: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)})
	if st, err := r.prov.OwnerState(r.operator(), id); err != nil || st.Status != ports.OwnerJoined {
		t.Errorf("OwnerState = %+v, %v", st, err)
	}
	if got, err := r.prov.ReissueOwnerInvitation(r.operator(), id); err != nil || got.Link != "" {
		t.Errorf("a link for an owner who joined: %+v, %v", got, err)
	}
	if _, err := r.prov.ReissueOwnerInvitation(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a clinic that does not exist: %v", err)
	}
	if _, err := r.prov.OwnerState(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("the state of a clinic that does not exist: %v", err)
	}
	// An archived or deleted clinic is not given a link.
	for _, st := range []domain.Status{domain.Archived, domain.Deleted} {
		r.store.SetStatus(id, st, "")
		if _, err := r.prov.ReissueOwnerInvitation(r.operator(), id); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("a link for a %s clinic: %v", st, err)
		}
	}
	// Only the platform operator.
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: id})
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "a staff member": staff} {
		if _, err := r.prov.ReissueOwnerInvitation(ctx, id); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("%s asked for a link: %v", name, err)
		}
		if _, err := r.prov.OwnerState(ctx, id); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("%s read the state: %v", name, err)
		}
	}
	if len(r.ident.Reissued()) != 2 { // the two above that were for the operator and a real clinic
		t.Errorf("Identity was asked for %d links", len(r.ident.Reissued()))
	}
}

func TestACluelessIdentityRefusalToReissueSaysSoInTenancysWords(t *testing.T) {
	r := newRig(t)
	in := form("mercy-never")
	r.ident.Fail(errors.New("keycloak is down"))
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || res.Failed == nil {
		t.Fatalf("CreateClinic = %+v, %v", res, err)
	}
	r.ident.Fail(nil)
	if _, err := r.prov.ReissueOwnerInvitation(r.operator(), in.ID); !errors.Is(err, ports.ErrNoOwnerInvitation) {
		t.Errorf("a clinic whose setup never wrote an invitation: %v", err)
	}
}
