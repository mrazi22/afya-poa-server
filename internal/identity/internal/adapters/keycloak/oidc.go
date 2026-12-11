// Package keycloak is Identity's side of Keycloak: the sign-in of staff (the authorisation-code flow
// with PKCE, ID5) and the small amount of administration Identity keeps in step (an organisation per
// clinic, switching a person's account off). It uses nothing but the standard library: the ID token
// is checked here, signature included, and nothing else is trusted from the network.
//
// Keycloak's exact behaviour for the second-factor claims and for its organisations API has not been
// verified against a running Keycloak (docs/adr/0009-staff-sign-in.md lists what is assumed); the
// tests run against an in-process identity provider that follows the standards.
package keycloak

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
)

// Config is how Identity talks to one realm of Keycloak.
type Config struct {
	// Issuer is the realm's address, https://<host>/realms/<realm>; it must equal the "iss" of every
	// token. http is accepted only for localhost.
	Issuer string
	// ClientID and ClientSecret are the confidential client the API signs people in with.
	ClientID     string
	ClientSecret string
	// RedirectURI is the API's /auth/callback address, registered at Keycloak.
	RedirectURI string
	// HTTP makes the requests; the default has a ten-second timeout.
	HTTP *http.Client
	// Now is the clock the token's times are checked against.
	Now func() time.Time
	// MFAMethods are the values of the token's "amr" claim that mean a second factor was used, and
	// MFAACR the values of "acr" that do. A token that shows neither is not a second-factor sign-in.
	MFAMethods []string
	MFAACR     []string
	// Skew is the clock difference tolerated on exp and iat.
	Skew time.Duration
}

// maxBody bounds what is read from Keycloak, so a wrong or hostile answer cannot fill memory.
const maxBody = 1 << 20

// Defaults for the claims that mean a second factor.
var (
	defaultMFAMethods = []string{"otp", "mfa", "hwk", "swk", "webauthn"}
	defaultMFAACR     = []string{"2", "mfa"}
)

// OIDC implements ports.OIDC.
type OIDC struct {
	cfg  Config
	http *http.Client
	now  func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

var _ ports.OIDC = (*OIDC)(nil)

// New checks the configuration and returns the client.
func New(cfg Config) (*OIDC, error) {
	if err := checkURL(cfg.Issuer, "Issuer", false); err != nil {
		return nil, err
	}
	if err := checkURL(cfg.RedirectURI, "RedirectURI", true); err != nil {
		return nil, err
	}
	if cfg.ClientID == "" {
		return nil, errors.New("keycloak: ClientID is required")
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MFAMethods == nil {
		cfg.MFAMethods = defaultMFAMethods
	}
	if cfg.MFAACR == nil {
		cfg.MFAACR = defaultMFAACR
	}
	if cfg.Skew == 0 {
		cfg.Skew = 30 * time.Second
	}
	return &OIDC{cfg: cfg, http: cfg.HTTP, now: cfg.Now}, nil
}

// checkURL requires https (http only for localhost) and no fragment.
func checkURL(raw, name string, pathOK bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("keycloak: %s must be an absolute address", name)
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return fmt.Errorf("keycloak: %s must be https", name)
	}
	if !pathOK && (u.Path == "" || u.Path == "/") {
		return fmt.Errorf("keycloak: %s must include the realm", name)
	}
	return nil
}

func (o *OIDC) endpoint(name string) string { return o.cfg.Issuer + "/protocol/openid-connect/" + name }

// AuthURL implements ports.OIDC.
func (o *OIDC) AuthURL(a ports.AuthRequest) string {
	v := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.cfg.ClientID},
		"redirect_uri":          {o.cfg.RedirectURI},
		"scope":                 {"openid email profile"},
		"state":                 {a.State},
		"nonce":                 {a.Nonce},
		"code_challenge":        {a.Challenge},
		"code_challenge_method": {"S256"},
	}
	if a.LoginHint != "" {
		v.Set("login_hint", a.LoginHint)
	}
	return o.endpoint("auth") + "?" + v.Encode()
}

// EndSessionURL implements ports.OIDC.
func (o *OIDC) EndSessionURL(postLogout string) string {
	v := url.Values{"client_id": {o.cfg.ClientID}}
	if postLogout != "" {
		v.Set("post_logout_redirect_uri", postLogout)
	}
	return o.endpoint("logout") + "?" + v.Encode()
}

// Exchange implements ports.OIDC: it trades the code for tokens and verifies the ID token.
func (o *OIDC) Exchange(ctx context.Context, code, verifier, nonce string) (domain.Claims, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {o.cfg.RedirectURI},
		"client_id":     {o.cfg.ClientID},
		"code_verifier": {verifier},
	}
	if o.cfg.ClientSecret != "" {
		form.Set("client_secret", o.cfg.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.endpoint("token"), strings.NewReader(form.Encode()))
	if err != nil {
		return domain.Claims{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	body, status, err := o.do(req)
	if err != nil {
		return domain.Claims{}, fmt.Errorf("keycloak: token request: %w", err)
	}
	if status != http.StatusOK {
		return domain.Claims{}, fmt.Errorf("keycloak: token endpoint answered %d", status)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.IDToken == "" {
		return domain.Claims{}, errors.New("keycloak: the token response has no ID token")
	}
	return o.verify(ctx, tok.IDToken, nonce)
}

// do sends the request and reads a bounded answer.
func (o *OIDC) do(req *http.Request) ([]byte, int, error) { return send(o.http, req) }

func send(c *http.Client, req *http.Request) ([]byte, int, error) {
	res, err := c.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, 0, err
	}
	if len(b) > maxBody {
		return nil, 0, errors.New("answer too large")
	}
	return b, res.StatusCode, nil
}

// idToken is the part of the token's payload that is read.
type idToken struct {
	Issuer        string          `json:"iss"`
	Subject       string          `json:"sub"`
	Audience      audience        `json:"aud"`
	Expires       *int64          `json:"exp"`
	IssuedAt      *int64          `json:"iat"`
	AuthTime      *int64          `json:"auth_time"`
	Nonce         string          `json:"nonce"`
	AuthorizedFor string          `json:"azp"`
	Email         string          `json:"email"`
	EmailVerified bool            `json:"email_verified"`
	Name          string          `json:"name"`
	AMR           json.RawMessage `json:"amr"`
	ACR           string          `json:"acr"`
}

// audience is the "aud" claim, which is a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// verify checks the token's signature and claims and returns what it vouches for. Only RS256 is
// accepted: a token that names any other algorithm, "none" included, is refused before any key is
// looked at.
func (o *OIDC) verify(ctx context.Context, raw, nonce string) (domain.Claims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return domain.Claims{}, errors.New("keycloak: the ID token is not a signed token")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodePart(parts[0], &header); err != nil || header.Alg != "RS256" {
		return domain.Claims{}, errors.New("keycloak: the ID token is not signed with RS256")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return domain.Claims{}, errors.New("keycloak: the signature is not valid base64")
	}
	key, err := o.key(ctx, header.Kid)
	if err != nil {
		return domain.Claims{}, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return domain.Claims{}, errors.New("keycloak: the ID token's signature does not check")
	}
	var c idToken
	if err := decodePart(parts[1], &c); err != nil {
		return domain.Claims{}, errors.New("keycloak: the ID token's claims cannot be read")
	}

	now := o.now()
	switch {
	case c.Issuer != o.cfg.Issuer:
		return domain.Claims{}, errors.New("keycloak: the ID token is from another issuer")
	case !slices.Contains(c.Audience, o.cfg.ClientID):
		return domain.Claims{}, errors.New("keycloak: the ID token is not for this client")
	case len(c.Audience) > 1 && c.AuthorizedFor != o.cfg.ClientID:
		return domain.Claims{}, errors.New("keycloak: the ID token was issued to another client")
	case c.Expires == nil || !now.Before(time.Unix(*c.Expires, 0).Add(o.cfg.Skew)):
		return domain.Claims{}, errors.New("keycloak: the ID token has expired")
	case c.IssuedAt != nil && time.Unix(*c.IssuedAt, 0).After(now.Add(o.cfg.Skew)):
		return domain.Claims{}, errors.New("keycloak: the ID token was issued in the future")
	case nonce == "" || c.Nonce != nonce:
		return domain.Claims{}, errors.New("keycloak: the ID token's nonce is not the one sent")
	case c.Subject == "":
		return domain.Claims{}, errors.New("keycloak: the ID token has no subject")
	}
	out := domain.Claims{Subject: c.Subject, Email: c.Email, EmailVerified: c.EmailVerified, Name: c.Name, MFA: o.secondFactor(c)}
	if c.AuthTime != nil {
		out.AuthTime = time.Unix(*c.AuthTime, 0).UTC()
	}
	return out, nil
}

// secondFactor reads whether the sign-in used a second factor from "amr" (a list of method names)
// or "acr" (an authentication context class).
func (o *OIDC) secondFactor(c idToken) bool {
	var amr []string
	if len(c.AMR) > 0 {
		if err := json.Unmarshal(c.AMR, &amr); err != nil {
			var one string
			if json.Unmarshal(c.AMR, &one) == nil {
				amr = []string{one}
			}
		}
	}
	for _, m := range amr {
		if slices.Contains(o.cfg.MFAMethods, m) {
			return true
		}
	}
	return c.ACR != "" && slices.Contains(o.cfg.MFAACR, c.ACR)
}

func decodePart(part string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// minRefetch is how soon the key set may be fetched again after a token names a key it does not
// hold, so a stream of forged tokens cannot make this a client of Keycloak's key endpoint.
const minRefetch = 30 * time.Second

// key returns the realm's public key with this id, fetching the key set the first time and when a
// token names a key not held (a rotation), at most once per minRefetch.
func (o *OIDC) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if k, ok := o.keys[kid]; ok {
		return k, nil
	}
	if o.keys != nil && o.now().Sub(o.fetchedAt) < minRefetch {
		return nil, errors.New("keycloak: the ID token names a key the realm does not publish")
	}
	keys, err := o.fetchKeys(ctx)
	if err != nil {
		return nil, err
	}
	o.keys, o.fetchedAt = keys, o.now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("keycloak: the ID token names a key the realm does not publish")
}

func (o *OIDC) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.endpoint("certs"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	body, status, err := o.do(req)
	if err != nil {
		return nil, fmt.Errorf("keycloak: key request: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("keycloak: key endpoint answered %d", status)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, errors.New("keycloak: the key set cannot be read")
	}
	out := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(n) < 256 { // 2048 bits at least
			continue
		}
		exp := new(big.Int).SetBytes(e)
		if !exp.IsInt64() || exp.Int64() < 3 || exp.Int64() > 1<<31-1 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exp.Int64())}
	}
	if len(out) == 0 {
		return nil, errors.New("keycloak: the realm publishes no usable signing key")
	}
	return out, nil
}
