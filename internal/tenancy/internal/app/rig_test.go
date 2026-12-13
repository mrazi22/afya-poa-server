package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// passing is a required check of Identity's that passes.
func passing(key string) domain.Check {
	return domain.Check{Key: key, Title: "The owner has joined", Required: true, Status: domain.CheckPass}
}

type rig struct {
	store *fake.Store
	vault *fake.Vault
	ident *fake.Identity
	clock *clock.Fake
	prov  *app.Provisioner
	reg   *app.Registry
	live  *app.GoLive
	bill  *app.Billing
	// content is the register, the countries and the settings; ct is the service over it.
	content *fake.Content
	ct      *app.Content
	// The way out: the object store, two modules that hold data and the service over them.
	blobs  *fake.Blobs
	intake *fake.Module
	notes  *fake.Module
	exit   *app.Exit
	ready  *fake.Readiness // Identity's readiness, as the console process lists it
	op     principal.Principal
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
	r := &rig{store: fake.NewStore(clk.Now), vault: fake.NewVault(), ident: fake.NewIdentity(), clock: clk,
		op: principal.Principal{Kind: principal.Platform, ID: ids.New()}}
	var err error
	r.prov, err = app.NewProvisioner(&app.Provisioner{Console: r.store, Vault: r.vault, Identity: r.ident, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.ready = &fake.Readiness{}
	r.ready.Answer(passing("owner_joined"))
	r.live, err = app.NewGoLive(&app.GoLive{
		Clinics: r.store, Store: r.store, Clock: clk,
		Sources: []ports.ReadinessSource{{Module: "identity", Readiness: r.ready}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.content = fake.NewContent()
	r.ct, err = app.NewContent(&app.Content{Store: r.content, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.bill, err = app.NewBilling(&app.Billing{Clinics: r.store, Store: r.store, Settings: r.content, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.blobs, r.intake, r.notes = fake.NewBlobs(), fake.NewModule("intake"), fake.NewModule("records")
	r.exit, err = app.NewExit(&app.Exit{
		Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs,
		Participants: []ports.Participant{r.intake.Participant(), r.notes.Participant()}, Required: []string{"intake", "records"}, Clock: clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.reg, err = app.NewRegistry(&app.Registry{Reader: r.store, Platform: r.content, Vault: r.vault, Clock: clk, BaseURL: "https://afyapoa.example"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// operator is a context signed in as the platform operator.
func (r *rig) operator() context.Context { return principal.With(context.Background(), r.op) }

func form(slug string) domain.NewClinic {
	return domain.NewClinic{
		ID: ids.New(), Slug: slug, Kind: domain.Real, LegalName: "Mercy Medical Services Ltd", DisplayName: "Mercy Clinic",
		OwnerEmail: "owner@mercy.example", PublicPhone: "0722 000 000",
	}
}

// create makes a clinic that finishes every step.
func (r *rig) create(t *testing.T, slug string) ids.ID {
	t.Helper()
	in := form(slug)
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || !res.Done {
		t.Fatalf("create %s: %+v, %v", slug, res, err)
	}
	return in.ID
}
