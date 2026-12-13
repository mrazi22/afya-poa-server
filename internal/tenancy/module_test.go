package tenancy_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
)

// A process that did not build the API side must not answer "no" or, worse, "yes" for the platform's
// questions: every one of them says the side is not configured.
func TestAProcessWithoutTheAPISideAnswersNoPlatformQuestion(t *testing.T) {
	m, err := tenancy.New(tenancy.Deps{Vault: fake.NewVault()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	h := tenancy.HashOf([]byte("x"))
	if _, err := m.Tenancy().Setting(ctx, "invoice_due_days"); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("Setting: %v", err)
	}
	if got, err := m.Tenancy().OpenCountries(ctx); !errors.Is(err, tenancy.ErrNotConfigured) || got != nil {
		t.Errorf("OpenCountries: %v %v", got, err)
	}
	if err := m.Tenancy().RequireSignoff(ctx, tenancy.SignoffBaseForm, h[:]); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("RequireSignoff: %v", err)
	}
}

// The owner's side of the way out is the same: without the console's side nobody can close, export or confirm.
func TestAProcessWithoutTheConsoleSideAnswersNoExitCall(t *testing.T) {
	m, err := tenancy.New(tenancy.Deps{Vault: fake.NewVault()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rec := func(context.Context, db.DBTX) error { return nil }
	clinic, bundle, owner := ids.New(), ids.New(), ids.New()
	x := m.Exit()
	if err := x.RequestClosure(ctx, clinic, owner, rec); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("RequestClosure: %v", err)
	}
	if _, err := x.StartExport(ctx, clinic, owner, rec); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("StartExport: %v", err)
	}
	if _, err := x.Bundle(ctx, clinic, bundle); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("Bundle: %v", err)
	}
	if _, err := x.ConfirmExport(ctx, clinic, bundle, "x", owner, rec); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("ConfirmExport: %v", err)
	}
	var sink bytes.Buffer
	if err := x.WriteBundle(ctx, clinic, bundle, &sink); !errors.Is(err, tenancy.ErrNotConfigured) || sink.Len() != 0 {
		t.Errorf("WriteBundle: %v", err)
	}
}
