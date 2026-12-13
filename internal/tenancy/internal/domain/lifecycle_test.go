package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

var allClasses = []domain.Class{domain.ClassRead, domain.ClassSignIn, domain.ClassWork, domain.ClassStart, domain.ClassAdmin, domain.ClassBilling, domain.ClassExport}

func TestEachModeAllowsExactlyTheClassesTheDesignSays(t *testing.T) {
	want := map[domain.Mode][]domain.Class{
		domain.Normal:   allClasses,
		domain.WindDown: {domain.ClassRead, domain.ClassSignIn, domain.ClassWork, domain.ClassAdmin, domain.ClassBilling, domain.ClassExport},
		domain.ReadOnly: {domain.ClassRead, domain.ClassSignIn, domain.ClassBilling, domain.ClassExport},
		domain.Sealed:   {domain.ClassSignIn, domain.ClassBilling, domain.ClassExport},
	}
	for mode, allowed := range want {
		for _, c := range allClasses {
			in := false
			for _, a := range allowed {
				in = in || a == c
			}
			if got := mode.Allows(c); got != in {
				t.Errorf("%s allows %s = %v, want %v", mode, c, got, in)
			}
		}
	}
}

func TestAnUnknownModeOrClassAllowsNothing(t *testing.T) {
	for _, m := range []domain.Mode{"", "NORMALISH", "normal"} {
		for _, c := range allClasses {
			if m.Allows(c) {
				t.Errorf("mode %q allows %s", m, c)
			}
		}
	}
	for _, c := range []domain.Class{"", "WRITE", "read"} {
		if domain.Normal.Allows(c) {
			t.Errorf("NORMAL allows the unknown class %q", c)
		}
	}
}

func TestTheBannerIsTheStrictestThingTrueOfTheClinic(t *testing.T) {
	cases := []struct {
		kind   domain.Kind
		status domain.Status
		reason domain.Reason
		want   domain.Banner
	}{
		{domain.Real, domain.Active, "", domain.BannerNone},
		{domain.Real, domain.PendingSetup, "", domain.BannerNone},
		{domain.Real, domain.PastDue, "", domain.BannerPastDue},
		{domain.Real, domain.Suspended, domain.Nonpayment, domain.BannerWindDown},
		{domain.Real, domain.Suspended, domain.Closure, domain.BannerWindDown},
		{domain.Real, domain.Suspended, domain.Cause, domain.BannerReadOnly},
		{domain.Real, domain.Suspended, domain.Incident, domain.BannerReadOnly},
		{domain.Real, domain.Suspended, "", domain.BannerReadOnly},
		{domain.Real, domain.Archived, "", domain.BannerSealed},
		{domain.Real, domain.Deleted, "", domain.BannerNone},
		{domain.Demo, domain.Active, "", domain.BannerDemo},
		{domain.Demo, domain.PendingSetup, "", domain.BannerDemo},
	}
	for _, c := range cases {
		if got := domain.BannerOf(c.kind, c.status, c.reason); got != c.want {
			t.Errorf("%s %s %q: %q, want %q", c.kind, c.status, c.reason, got, c.want)
		}
	}
}

func TestOnlyCauseAndIncidentAreForTheOperatorToGiveAndANoteIsNeeded(t *testing.T) {
	for _, r := range []domain.Reason{domain.Cause, domain.Incident} {
		if got, err := domain.CleanSuspendReason(r); err != nil || got != r {
			t.Errorf("%s: %v", r, err)
		}
	}
	for _, r := range []domain.Reason{domain.Nonpayment, domain.Closure, "", "OTHER"} {
		if _, err := domain.CleanSuspendReason(r); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%q: %v", r, err)
		}
	}
	if n, err := domain.CleanLifecycleNote("  patient complaint  "); err != nil || n != "patient complaint" {
		t.Errorf("%q, %v", n, err)
	}
	for _, n := range []string{"", "   ", strings.Repeat("a", 501)} {
		if _, err := domain.CleanLifecycleNote(n); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%d chars: %v", len(n), err)
		}
	}
	if _, err := domain.CleanLifecycleNote(strings.Repeat("é", 500)); err != nil {
		t.Errorf("500 characters of two bytes each: %v", err)
	}
}

func TestWhoCanBeSuspendedAndReinstated(t *testing.T) {
	type c struct {
		kind   domain.Kind
		status domain.Status
		reason domain.Reason
	}
	for _, in := range []c{{domain.Real, domain.Active, ""}, {domain.Real, domain.PastDue, ""}, {domain.Real, domain.Suspended, domain.Nonpayment}} {
		if !domain.CanSuspend(in.kind, in.status, in.reason) {
			t.Errorf("%+v cannot be suspended", in)
		}
	}
	for _, in := range []c{
		{domain.Demo, domain.Active, ""}, {domain.Real, domain.PendingSetup, ""}, {domain.Real, domain.Archived, ""}, {domain.Real, domain.Deleted, ""},
		{domain.Real, domain.Suspended, domain.Cause}, {domain.Real, domain.Suspended, domain.Incident}, {domain.Real, domain.Suspended, domain.Closure},
	} {
		if domain.CanSuspend(in.kind, in.status, in.reason) {
			t.Errorf("%+v can be suspended", in)
		}
	}
	for _, r := range []domain.Reason{domain.Cause, domain.Incident} {
		if !domain.CanReinstate(domain.Suspended, r) {
			t.Errorf("%s cannot be reinstated", r)
		}
	}
	for _, in := range []c{{domain.Real, domain.Suspended, domain.Nonpayment}, {domain.Real, domain.Suspended, domain.Closure}, {domain.Real, domain.Suspended, ""}, {domain.Real, domain.Active, domain.Cause}, {domain.Real, domain.Archived, domain.Cause}} {
		if domain.CanReinstate(in.status, in.reason) {
			t.Errorf("%+v can be reinstated", in)
		}
	}
}
