package fake

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// ErrKeycloakDown is what a broken fake neighbour returns.
var ErrKeycloakDown = errors.New("fake: Keycloak is down")

// OIDC is a Keycloak that answers with the claims a test sets. It checks the PKCE verifier and the
// nonce like the real one would, so a use case that sent the wrong ones fails.
type OIDC struct {
	mu     sync.Mutex
	codes  map[string]issued
	Issued int
}

type issued struct {
	claims    domain.Claims
	challenge string
	nonce     string
}

var _ ports.OIDC = (*OIDC)(nil)

// NewOIDC returns an empty provider.
func NewOIDC() *OIDC { return &OIDC{codes: map[string]issued{}} }

// Approve records that the person with these claims finished the visit that began with auth, and
// returns the code Keycloak would put in the callback.
func (o *OIDC) Approve(authURL string, c domain.Claims) string {
	u, err := url.Parse(authURL)
	if err != nil {
		panic(err)
	}
	q := u.Query()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Issued++
	code := "code-" + ids.New().String()
	o.codes[code] = issued{claims: c, challenge: q.Get("code_challenge"), nonce: q.Get("nonce")}
	return code
}

// AuthURL implements ports.OIDC.
func (o *OIDC) AuthURL(a ports.AuthRequest) string {
	v := url.Values{"state": {a.State}, "nonce": {a.Nonce}, "code_challenge": {a.Challenge}, "code_challenge_method": {"S256"}}
	if a.LoginHint != "" {
		v.Set("login_hint", a.LoginHint)
	}
	return "https://keycloak.test/auth?" + v.Encode()
}

// Exchange implements ports.OIDC.
func (o *OIDC) Exchange(_ context.Context, code, verifier, nonce string) (domain.Claims, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	is, ok := o.codes[code]
	if !ok {
		return domain.Claims{}, errors.New("fake: unknown code")
	}
	delete(o.codes, code) // a code is used once
	if is.nonce != nonce || is.challenge != challengeOf(verifier) {
		return domain.Claims{}, errors.New("fake: verifier or nonce does not match")
	}
	return is.claims, nil
}

// EndSessionURL implements ports.OIDC.
func (o *OIDC) EndSessionURL(postLogout string) string {
	return "https://keycloak.test/logout?post_logout_redirect_uri=" + url.QueryEscape(postLogout)
}

// Directory is a Keycloak admin that remembers what it was asked.
type Directory struct {
	mu            sync.Mutex
	Organisations map[ids.ID]string
	Enabled       map[string]bool
	Fail          error
}

var _ ports.Directory = (*Directory)(nil)

// NewDirectory returns an empty directory.
func NewDirectory() *Directory {
	return &Directory{Organisations: map[ids.ID]string{}, Enabled: map[string]bool{}}
}

// EnsureOrganisation implements ports.Directory.
func (d *Directory) EnsureOrganisation(_ context.Context, clinic ids.ID, alias, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Fail != nil {
		return d.Fail
	}
	d.Organisations[clinic] = alias
	return nil
}

// SetEnabled implements ports.Directory.
func (d *Directory) SetEnabled(_ context.Context, subject string, enabled bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Fail != nil {
		return d.Fail
	}
	d.Enabled[subject] = enabled
	return nil
}

// StaffMailer keeps the invitations it was asked to send.
type StaffMailer struct {
	mu   sync.Mutex
	Sent []ports.InvitationMessage
	Fail error
}

var _ ports.StaffMailer = (*StaffMailer)(nil)

// SendInvitation implements ports.StaffMailer.
func (m *StaffMailer) SendInvitation(_ context.Context, msg ports.InvitationMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return m.Fail
	}
	m.Sent = append(m.Sent, msg)
	return nil
}

// Last returns the latest invitation.
func (m *StaffMailer) Last() (ports.InvitationMessage, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Sent) == 0 {
		return ports.InvitationMessage{}, false
	}
	return m.Sent[len(m.Sent)-1], true
}

// StaffClinics is Tenancy as seen by staff sign-in.
type StaffClinics struct {
	mu      sync.Mutex
	clinics map[ids.ID]ports.StaffClinic
	Fail    error
}

var _ ports.StaffClinics = (*StaffClinics)(nil)

// NewStaffClinics returns a Tenancy that knows no clinic.
func NewStaffClinics() *StaffClinics { return &StaffClinics{clinics: map[ids.ID]ports.StaffClinic{}} }

// Set makes the clinic as given.
func (c *StaffClinics) Set(id ids.ID, info ports.StaffClinic) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clinics[id] = info
}

// StaffClinic implements ports.StaffClinics.
func (c *StaffClinics) StaffClinic(_ context.Context, id ids.ID) (ports.StaffClinic, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Fail != nil {
		return ports.StaffClinic{}, c.Fail
	}
	return c.clinics[id], nil // an unknown clinic is the zero value: closed
}

// BySlug implements ports.StaffClinics.
func (c *StaffClinics) BySlug(_ context.Context, slug string) (ids.ID, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Fail != nil {
		return ids.ID{}, false, c.Fail
	}
	for id, info := range c.clinics {
		if info.Slug == slug {
			return id, true, nil
		}
	}
	return ids.ID{}, false, nil
}

// People seals with a fixed marker so a test can read it back: it is a fake, not a cipher.
type People struct{}

var _ ports.PersonSealer = People{}

// Seal implements ports.PersonSealer.
func (People) Seal(_ context.Context, plain []byte) ([]byte, error) {
	return append([]byte("sealed:"), plain...), nil
}

// Open implements ports.PersonSealer.
func (People) Open(_ context.Context, sealed []byte) ([]byte, error) {
	if len(sealed) < 7 || string(sealed[:7]) != "sealed:" {
		return nil, errors.New("fake: not sealed")
	}
	return sealed[7:], nil
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
