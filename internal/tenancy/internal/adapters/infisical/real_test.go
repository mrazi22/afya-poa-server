package infisical_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/infisical"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// TestAgainstARealInfisical runs the adapter against a real Infisical when TEST_INFISICAL_URL,
// TEST_INFISICAL_CLIENT_ID, TEST_INFISICAL_CLIENT_SECRET, TEST_INFISICAL_PROJECT_ID and
// TEST_INFISICAL_ENV are set (TEST_INFISICAL_PATH optional, default "/"). Otherwise it skips: the
// other tests in this package use a fake written from the documentation.
func TestAgainstARealInfisical(t *testing.T) {
	url := os.Getenv("TEST_INFISICAL_URL")
	if url == "" {
		t.Skip("TEST_INFISICAL_URL is not set")
	}
	v, err := infisical.New(infisical.Config{
		BaseURL: url, ClientID: os.Getenv("TEST_INFISICAL_CLIENT_ID"), ClientSecret: os.Getenv("TEST_INFISICAL_CLIENT_SECRET"),
		ProjectID: os.Getenv("TEST_INFISICAL_PROJECT_ID"), Environment: os.Getenv("TEST_INFISICAL_ENV"), SecretPath: os.Getenv("TEST_INFISICAL_PATH"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, c := context.Background(), ids.New()
	if _, err := v.Get(ctx, c, 1); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Fatalf("a key that was never made: %v", err)
	}
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	first, err := v.Get(ctx, c, 1)
	if err != nil || len(first) != 32 {
		t.Fatalf("Get = %d bytes, %v", len(first), err)
	}
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatalf("a second Create: %v", err)
	}
	again, _ := v.Get(ctx, c, 1)
	if string(first) != string(again) {
		t.Error("a second Create changed the key")
	}
	// The test cleans up after itself, which is also the check that a key can be destroyed: it is gone, and
	// destroying it again is not an error.
	if err := v.Destroy(ctx, c, 1); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := v.Get(ctx, c, 1); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Errorf("a destroyed key reads back: %v", err)
	}
	if err := v.Destroy(ctx, c, 1); err != nil {
		t.Errorf("destroying a key that is gone: %v", err)
	}
}
