package ports

import (
	"context"
	"errors"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// Credentials are a clinic's own Daraja credentials. They are loaded from the secrets store when needed and kept
// in memory only: never in the database, a log line, an event or an error message (design section 9).
type Credentials struct {
	Shortcode      string
	ShortcodeType  string // PAYBILL or TILL
	ConsumerKey    string
	ConsumerSecret string
	Passkey        string
}

// String hides every secret, so a credential that ends up in a log line or an error shows nothing.
func (c Credentials) String() string {
	return "payments.Credentials{shortcode " + c.Shortcode + ", secrets hidden}"
}

// GoString does the same for %#v.
func (c Credentials) GoString() string { return c.String() }

// LogValue keeps the secrets out of a structured log line: slog asks a value for this before it writes it.
func (c Credentials) LogValue() slog.Value { return slog.StringValue(c.String()) }

// MarshalJSON does the same for anything that is encoded, an event payload or a log line in JSON.
func (c Credentials) MarshalJSON() ([]byte, error) { return []byte(`"` + c.String() + `"`), nil }

// STKRequest asks for an M-Pesa prompt on a patient's phone.
type STKRequest struct {
	Amount      money.Money
	Phone       string // +2547... or +2541...
	Reference   string // the payment's short reference, shown on the phone and the statement
	Description string
	CallbackURL string
}

// STKResponse is Safaricom's answer to a prompt request. Accepted means the prompt was sent, not that it was paid.
type STKResponse struct {
	CheckoutRequestID string
	MerchantRequestID string
	Accepted          bool
	Code              string
	Description       string
}

// STKQuery is Safaricom's answer to "what became of this prompt?". It proves that Safaricom considers the prompt
// paid, or failed, or does not know yet; it carries no receipt code (the code comes from the callback).
type STKQuery struct {
	ResultCode  int
	Description string
	// Known is false when Safaricom has no result yet.
	Known bool
}

// Gateway is what the use cases need from Safaricom. A fake implements it for tests; the Daraja adapter arrives
// in M3. Later: C2B registration, transaction status and reversal.
type Gateway interface {
	InitiateSTK(ctx context.Context, c Credentials, r STKRequest) (STKResponse, error)
	QuerySTK(ctx context.Context, c Credentials, checkoutRequestID string) (STKQuery, error)
}

// Errors a gateway returns when it cannot give an answer. A timeout is not a failure of the payment: nobody
// knows whether the prompt reached the phone.
var (
	ErrGatewayTimeout     = errors.New("payments: the gateway did not answer in time")
	ErrGatewayUnavailable = errors.New("payments: the gateway is unavailable")
	ErrGatewayMalformed   = errors.New("payments: the gateway's answer could not be read")
)
