package audit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
)

// TestAuditsOwnActionsAreInTheCatalogue pins the six actions of design decision AU3, with the
// category each belongs to.
func TestAuditsOwnActionsAreInTheCatalogue(t *testing.T) {
	want := map[string]string{
		"audit.viewer.opened":       "ACCESS",
		"audit.export.created":      "ACCESS",
		"audit.anomaly.reviewed":    "ADMIN",
		"audit.incident_review.run": "ADMIN",
		"audit.rule.changed":        "PLATFORM",
		"audit.verify.run":          "PLATFORM",
	}
	got := map[string]string{}
	for _, k := range catalogue.Keys() {
		if strings.HasPrefix(k.String(), "audit.test.") {
			continue // added by export_test.go
		}
		if !strings.HasPrefix(k.String(), "audit.") {
			continue // another module's action: pinned in its own test
		}
		def, _ := catalogue.Lookup(k)
		got[k.String()] = string(def.Category)
	}
	for key, category := range want {
		if got[key] != category {
			t.Errorf("%s: category %q, want %q", key, got[key], category)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the catalogue holds %d audit actions, want %d: %v", len(got), len(want), got)
	}
}

// TestIdentityActionsAreInTheCatalogue pins the one action Identity S0 records: a refusal, written as
// a DENIED entry. It is a SECURITY entry, so a failure to write it never turns a refusal into an
// error, it must name the permission as its reason, and it takes the subjects Identity can be asked
// about (internal/wiring checks that those are the same as Identity's resource kinds).
func TestIdentityActionsAreInTheCatalogue(t *testing.T) {
	def, ok := catalogue.Lookup(IdentityAuthzRefused)
	if !ok {
		t.Fatal("identity.authz.refused is not in the catalogue")
	}
	if IdentityAuthzRefused.String() != "identity.authz.refused" || def.Category != "SECURITY" || def.Retention != "SECURITY" {
		t.Errorf("got %s, category %s, retention %s", IdentityAuthzRefused, def.Category, def.Retention)
	}
	if !def.Category.FailOpen() {
		t.Error("a refusal's entry must be best effort")
	}
	if len(def.Subjects) != 7 || def.SubjectRequired {
		t.Errorf("subjects %v, required %v", def.Subjects, def.SubjectRequired)
	}
}

// TestPatientSignInActionsAreInTheCatalogue pins the five facts Identity S1 records. All are SECURITY
// entries (best effort, the shortest retention), none may carry free text, and the only reasons are
// the two that come from a closed list: a limit's scope and a reason for ending sessions.
func TestPatientSignInActionsAreInTheCatalogue(t *testing.T) {
	for _, tc := range []struct {
		key       ActionKey
		name      string
		subjects  []string
		mandatory bool
		reason    bool
	}{
		{IdentityOTPRequested, "identity.otp.requested", []string{"challenge"}, true, false},
		{IdentityLoginSucceeded, "identity.login.succeeded", []string{"session"}, true, false},
		{IdentityLoginFailed, "identity.login.failed", []string{"challenge"}, false, false},
		{IdentitySessionRevoked, "identity.session.revoked", []string{"patient"}, true, true},
		{IdentityRateLimitTripped, "identity.rate_limit.tripped", nil, false, true},
		{IdentityStaffLoginSucceeded, "identity.staff.login.succeeded", []string{"session"}, true, false},
		{IdentityStaffLoginFailed, "identity.staff.login.failed", nil, false, true},
		{IdentityStaffSessionRevoked, "identity.staff.session.revoked", []string{"user"}, true, true},
	} {
		def, ok := catalogue.Lookup(tc.key)
		if !ok {
			t.Errorf("%s is not in the catalogue", tc.name)
			continue
		}
		if tc.key.String() != tc.name || def.Category != "SECURITY" || def.Retention != "SECURITY" || !def.Category.FailOpen() {
			t.Errorf("%s: got %s, category %s, retention %s", tc.name, tc.key, def.Category, def.Retention)
		}
		if strings.Join(def.Subjects, ",") != strings.Join(tc.subjects, ",") || def.SubjectRequired != tc.mandatory {
			t.Errorf("%s: subjects %v (required %v), want %v (required %v)", tc.name, def.Subjects, def.SubjectRequired, tc.subjects, tc.mandatory)
		}
		if (def.Reason == domain.ReasonRequired) != tc.reason {
			t.Errorf("%s: reason rule %v, want required=%v", tc.name, def.Reason, tc.reason)
		}
		if len(def.Sections) != 0 {
			t.Errorf("%s names sections", tc.name)
		}
	}
}

// TestStaffManagementActionsAreInTheCatalogue pins the four Identity S2 facts about who may do what
// at a clinic. They are ADMIN entries kept as long as the clinic's records, and hold ids and one
// fixed word, never a name or an address.
func TestStaffManagementActionsAreInTheCatalogue(t *testing.T) {
	for _, tc := range []struct {
		key      ActionKey
		name     string
		subject  string
		reasoned bool
	}{
		{IdentityStaffInvited, "identity.staff.invited", "invitation", false},
		{IdentityStaffJoined, "identity.staff.joined", "user", false},
		{IdentityStaffRolesChanged, "identity.staff.roles_changed", "user", true},
		{IdentityStaffRemoved, "identity.staff.removed", "user", false},
	} {
		def, ok := catalogue.Lookup(tc.key)
		if !ok {
			t.Errorf("%s is not in the catalogue", tc.name)
			continue
		}
		if tc.key.String() != tc.name || def.Category != domain.Admin || def.Retention != domain.RetainClinical || def.Category.FailOpen() {
			t.Errorf("%s: got %s, category %s, retention %s", tc.name, tc.key, def.Category, def.Retention)
		}
		if strings.Join(def.Subjects, ",") != tc.subject || !def.SubjectRequired || (def.Reason == domain.ReasonRequired) != tc.reasoned || len(def.Sections) != 0 {
			t.Errorf("%s: subjects %v required %v reason %v", tc.name, def.Subjects, def.SubjectRequired, def.Reason)
		}
	}
}

// TestTheOwnersExitActionsAreInTheCatalogue pins the three entries the clinic owner's way out writes in the clinic's
// own chain: ADMIN, kept as long as the clinic's records, each about the clinic and with no free-text reason.
func TestTheOwnersExitActionsAreInTheCatalogue(t *testing.T) {
	for _, tc := range []struct {
		key  ActionKey
		name string
	}{
		{TenancyClosureRequested, "tenancy.closure.requested"},
		{TenancyExportCreated, "tenancy.export.created"},
		{TenancyExportConfirmed, "tenancy.export.confirmed"},
	} {
		def, ok := catalogue.Lookup(tc.key)
		if !ok {
			t.Errorf("%s is not in the catalogue", tc.name)
			continue
		}
		if tc.key.String() != tc.name || def.Category != domain.Admin || def.Retention != domain.RetainClinical || def.Category.FailOpen() {
			t.Errorf("%s: got %s, category %s, retention %s", tc.name, tc.key, def.Category, def.Retention)
		}
		if strings.Join(def.Subjects, ",") != "clinic" || !def.SubjectRequired || def.Reason == domain.ReasonRequired || len(def.Sections) != 0 {
			t.Errorf("%s: subjects %v required %v reason %v", tc.name, def.Subjects, def.SubjectRequired, def.Reason)
		}
	}
}

// TestPaymentsActionsAreInTheCatalogue pins the three actions Payments M0 records: money made real, a
// waiver, and money owed back. All are CHANGE entries kept as financial records, with the payment or refund
// as the required subject and no reason.
func TestPaymentsActionsAreInTheCatalogue(t *testing.T) {
	for _, tc := range []struct {
		key     ActionKey
		name    string
		subject string
	}{
		{PaymentsPaymentConfirmed, "payments.payment.confirmed", "payment"},
		{PaymentsPaymentWaived, "payments.payment.waived", "payment"},
		{PaymentsRefundRequested, "payments.refund.requested", "refund"},
	} {
		def, ok := catalogue.Lookup(tc.key)
		if !ok {
			t.Errorf("%s is not in the catalogue", tc.name)
			continue
		}
		if tc.key.String() != tc.name || def.Category != domain.Change || def.Retention != domain.RetainFinancial || def.Category.FailOpen() {
			t.Errorf("%s: got %s, category %s, retention %s", tc.name, tc.key, def.Category, def.Retention)
		}
		if strings.Join(def.Subjects, ",") != tc.subject || !def.SubjectRequired || def.Reason == domain.ReasonRequired || len(def.Sections) != 0 {
			t.Errorf("%s: subjects %v required %v reason %v", tc.name, def.Subjects, def.SubjectRequired, def.Reason)
		}
	}
}

// TestActionsLiveInTheirModulesFile is the build check on the catalogue: every action is declared
// by a define call in actions_<module>.go, with that module's name, so a reviewer who owns a module
// sees every change to its actions in one file. Nothing else in the package may call define.
func TestActionsLiveInTheirModulesFile(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	calls := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		module, isActionsFile := strings.CutPrefix(strings.TrimSuffix(name, ".go"), "actions_")
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "define" {
				return true
			}
			calls++
			switch {
			case !isActionsFile:
				t.Errorf("%s: define is called outside an actions_<module>.go file", name)
			case len(call.Args) == 0:
				t.Errorf("%s: define without arguments", name)
			default:
				// The module must be written out as a string, so the check can read it.
				lit, isLit := call.Args[0].(*ast.BasicLit)
				if !isLit {
					t.Errorf("%s: the first argument of define must be the module's name as a string literal", name)
					break
				}
				if got, err := strconv.Unquote(lit.Value); err != nil || got != module {
					t.Errorf("%s: an action defined with module %s, but the file is for %q", name, lit.Value, module)
				}
			}
			return true
		})
	}
	if calls == 0 {
		t.Error("found no define calls at all: the check is looking in the wrong place")
	}
}

// TestTenancyConsoleActionsAreInTheCatalogue pins the actions of the console: PLATFORM entries
// of the platform's own chain, kept like financial records, that fail closed.
func TestTenancyConsoleActionsAreInTheCatalogue(t *testing.T) {
	for _, tc := range []struct {
		key     ActionKey
		name    string
		subject string
	}{
		{TenancyConsoleLoginSucceeded, "tenancy.console.login.succeeded", "session"},
		{TenancyClinicCreateRequested, "tenancy.clinic.create_requested", "clinic"},
		{TenancyClinicSetupRun, "tenancy.clinic.setup_run", "clinic"},
		{TenancyClinicOwnerLinkIssued, "tenancy.clinic.owner_link_issued", "clinic"},
		{TenancyClinicManualCheckRecorded, "tenancy.clinic.manual_check_recorded", "clinic"},
		{TenancyClinicWentLive, "tenancy.clinic.went_live", "clinic"},
		{TenancyClinicSuspended, "tenancy.clinic.suspended", "clinic"},
		{TenancyClinicReinstated, "tenancy.clinic.reinstated", "clinic"},
		{TenancyPlanChanged, "tenancy.plan.changed", "plan"},
		{TenancyClinicBillingDaySet, "tenancy.clinic.billing_day_set", "clinic"},
		{TenancyClinicSubscriptionChanged, "tenancy.clinic.subscription_changed", "clinic"},
		{TenancyInvoiceEdited, "tenancy.invoice.edited", "invoice"},
		{TenancyInvoiceVoided, "tenancy.invoice.voided", "invoice"},
		{TenancyInvoiceIssued, "tenancy.invoice.issued", "invoice"},
		{TenancyInvoicePaymentRecorded, "tenancy.invoice.payment_recorded", "invoice"},
		{TenancyInvoiceCreditNoted, "tenancy.invoice.credit_noted", "invoice"},
		{TenancyPlatformRealDataOpened, "tenancy.platform.real_data_opened", ""},
		{TenancyPlatformRealDataClosed, "tenancy.platform.real_data_closed", ""},
		{TenancySignoffRecorded, "tenancy.signoff.recorded", "signoff"},
		{TenancyContentReleased, "tenancy.content.released", "release"},
		{TenancyCountryEnabled, "tenancy.country.enabled", ""},
		{TenancyCountryDisabled, "tenancy.country.disabled", ""},
		{TenancySettingChanged, "tenancy.setting.changed", ""},
		{TenancyClinicArchived, "tenancy.clinic.archived", "clinic"},
		{TenancyClinicReopened, "tenancy.clinic.reopened", "clinic"},
		{TenancyClinicExportPrepared, "tenancy.clinic.export_prepared", "clinic"},
		{TenancyClinicErasureStarted, "tenancy.clinic.erasure_started", "clinic"},
		{TenancyClinicErased, "tenancy.clinic.erased", "clinic"},
		{TenancyKeyDestroyed, "tenancy.key.destroyed", "clinic"},
		{TenancyClinicDemoReset, "tenancy.clinic.demo_reset", "clinic"},
	} {
		def, ok := catalogue.Lookup(tc.key)
		if !ok {
			t.Errorf("%s is not in the catalogue", tc.name)
			continue
		}
		if tc.key.String() != tc.name || def.Category != domain.Platform || def.Retention != domain.RetainFinancial || def.Category.FailOpen() {
			t.Errorf("%s: got %s, category %s, retention %s", tc.name, tc.key, def.Category, def.Retention)
		}
		if strings.Join(def.Subjects, ",") != tc.subject || def.SubjectRequired != (tc.subject != "") || def.Reason != domain.ReasonForbidden {
			t.Errorf("%s: subjects %v (required %v), reason rule %v", tc.name, def.Subjects, def.SubjectRequired, def.Reason)
		}
	}
}
