package tenancy_test

import (
	"context"
	"errors"
	"testing"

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
