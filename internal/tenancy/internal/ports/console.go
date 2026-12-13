package ports

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// AuthRequest is what the redirect to Keycloak carries.
type AuthRequest struct {
	State     string
	Nonce     string
	Challenge string // the PKCE challenge, S256
}

// OIDC is Keycloak as the console's sign-in provider. Exchange checks the whole token (signature,
// issuer, audience, expiry, nonce) before it returns anything.
type OIDC interface {
	AuthURL(a AuthRequest) string
	Exchange(ctx context.Context, code, verifier, nonce string) (domain.Claims, error)
	EndSessionURL(postLogout string) string
}

// Fact is something the console records on the platform's own chain of the audit trail. Wiring maps
// each to a catalogue action.
type Fact string

// The facts.
const (
	FactConsoleLogin          Fact = "console.login.succeeded"
	FactClinicCreateRequested Fact = "clinic.create_requested"
	FactClinicSetupRun        Fact = "clinic.setup_run"
	FactClinicOwnerLinkIssued Fact = "clinic.owner_link_issued"

	FactClinicManualCheckRecorded Fact = "clinic.manual_check_recorded"
	FactClinicWentLive            Fact = "clinic.went_live"
	FactClinicSuspended           Fact = "clinic.suspended"
	FactClinicReinstated          Fact = "clinic.reinstated"
	FactRealDataOpened            Fact = "platform.real_data_opened"
	FactRealDataClosed            Fact = "platform.real_data_closed"

	FactPlanChanged            Fact = "plan.changed"
	FactBillingDaySet          Fact = "clinic.billing_day_set"
	FactSubscriptionChanged    Fact = "clinic.subscription_changed"
	FactInvoiceEdited          Fact = "invoice.edited"
	FactInvoiceVoided          Fact = "invoice.voided"
	FactInvoiceIssued          Fact = "invoice.issued"
	FactInvoicePaymentRecorded Fact = "invoice.payment_recorded"
	FactInvoiceCreditNoted     Fact = "invoice.credit_noted"

	FactSignoffRecorded Fact = "signoff.recorded"
	FactContentReleased Fact = "content.released"
	FactCountryEnabled  Fact = "country.enabled"
	FactCountryDisabled Fact = "country.disabled"
	FactSettingChanged  Fact = "setting.changed"

	FactClinicArchived Fact = "clinic.archived"
	FactClinicReopened Fact = "clinic.reopened"
	FactExportPrepared Fact = "clinic.export_prepared"
	FactErasureStarted Fact = "clinic.erasure_started"
	FactClinicErased   Fact = "clinic.erased"
	FactKeyDestroyed   Fact = "key.destroyed"
	FactDemoReset      Fact = "clinic.demo_reset"
)

// Subject is what a fact was done to: a kind such as "clinic" and the id.
type Subject struct {
	Kind string
	ID   ids.ID
}

// Facts records the console's actions. The principal (the operator, with the session) is in ctx, and
// the entry is written in tx, so it exists if and only if the action committed. It fails closed.
type Facts interface {
	RecordPlatform(ctx context.Context, tx db.DBTX, f Fact, s Subject) error
}

// Secrets makes and hashes what the console hands to a browser.
type Secrets interface {
	// NewToken returns an unguessable URL-safe value.
	NewToken() (string, error)
	// HashToken is the keyed hash a token is stored as.
	HashToken(purpose, token string) []byte
}

// ConsoleStore is what the console's sign-in and sessions keep in the database.
type ConsoleStore interface {
	// InsertLogin keeps a visit to Keycloak.
	InsertLogin(ctx context.Context, l domain.ConsoleLogin) error
	// TakeLogin returns the visit with this state hash and deletes it, so a state works once. It
	// returns false for an unknown or expired one.
	TakeLogin(ctx context.Context, stateHash []byte, now time.Time) (domain.ConsoleLogin, bool, error)

	// StartSession finds the active operator with this subject, saves their name and last sign-in,
	// inserts the session for them and calls record in the same transaction (the entry that says
	// they signed in), all or none. It returns false when there is no active operator with this
	// subject, and then nothing is written.
	StartSession(ctx context.Context, subject, name string, s domain.ConsoleSession, now time.Time,
		record func(ctx context.Context, tx db.DBTX, op domain.Operator) error) (domain.Operator, bool, error)
	// Session finds the session for this cookie hash and its operator, who must still be active.
	Session(ctx context.Context, tokenHash []byte) (domain.ConsoleSession, domain.Operator, bool, error)
	// Touch records activity: it moves last_seen_at forward, never backward.
	Touch(ctx context.Context, session ids.ID, now time.Time) error
	// Revoke ends one session. Calling it for an ended session changes nothing.
	Revoke(ctx context.Context, session ids.ID, now time.Time) error
	// InTx runs fn in one transaction on the console's pool.
	InTx(ctx context.Context, fn func(tx db.DBTX) error) error

	// AddOperator lists a person as allowed to operate the platform. Their subject must be new.
	AddOperator(ctx context.Context, op domain.Operator) error
	// SetOperatorStatus enables or disables an operator, and when disabling ends their sessions.
	SetOperatorStatus(ctx context.Context, subject string, status domain.OperatorStatus, now time.Time) (bool, error)
}

// ConsoleReader is what the console's lists and health read. It sees every clinic's row in the
// tenancy schema and no other table.
type ConsoleReader interface {
	List(ctx context.Context, f domain.ListFilter) ([]domain.ClinicSummary, error)
	Detail(ctx context.Context, clinic ids.ID) (domain.ClinicDetail, bool, error)
	Health(ctx context.Context, now time.Time) (domain.Health, error)
	// Signals reads, in one snapshot, the numbers the alerts' rules use. now is this process's clock; the
	// reader also reads the database's, so a drift between them shows.
	Signals(ctx context.Context, now time.Time) (domain.Signals, error)
}
