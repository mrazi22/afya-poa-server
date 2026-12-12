package keycloak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// AdminConfig is how Identity administers one realm: a service-account client of that realm with the
// rights to manage organisations and users.
type AdminConfig struct {
	// Issuer is the realm's address, as for sign-in; the admin API is derived from it.
	Issuer       string
	ClientID     string
	ClientSecret string
	HTTP         *http.Client
	Now          func() time.Time
}

// Admin implements ports.Directory over Keycloak's admin REST API. The membership table stays the
// authority for what a person may do; this keeps Keycloak's own list in step (an organisation per
// clinic, a switched-off account for someone who left their last clinic).
//
// The organisations endpoint is that of Keycloak 26. It has not been verified against a running
// server (ADR 0009).
type Admin struct {
	cfg     AdminConfig
	http    *http.Client
	now     func() time.Time
	base    string // https://host[/prefix]
	realm   string
	mu      sync.Mutex
	token   string
	expires time.Time
}

var _ ports.Directory = (*Admin)(nil)

// NewAdmin checks the configuration and returns the client.
func NewAdmin(cfg AdminConfig) (*Admin, error) {
	if err := checkURL(cfg.Issuer, "Issuer", false); err != nil {
		return nil, err
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("keycloak: the admin client needs a ClientID and a ClientSecret")
	}
	u, _ := url.Parse(strings.TrimRight(cfg.Issuer, "/"))
	i := strings.LastIndex(u.Path, "/realms/")
	if i < 0 || strings.Contains(u.Path[i+len("/realms/"):], "/") {
		return nil, errors.New("keycloak: Issuer must end in /realms/<realm>")
	}
	a := &Admin{cfg: cfg, http: cfg.HTTP, now: cfg.Now, realm: u.Path[i+len("/realms/"):]}
	u.Path = u.Path[:i]
	a.base = u.String()
	if a.http == nil {
		a.http = &http.Client{Timeout: 10 * time.Second}
	}
	if a.now == nil {
		a.now = time.Now
	}
	return a, nil
}

// bearer returns a service-account token, fetching a new one a minute before the old one ends.
func (a *Admin) bearer(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.now().Add(time.Minute).Before(a.expires) {
		return a.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {a.cfg.ClientID}, "client_secret": {a.cfg.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(a.cfg.Issuer, "/")+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, status, err := send(a.http, req)
	if err != nil {
		return "", fmt.Errorf("keycloak: admin token: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("keycloak: the admin token endpoint answered %d", status)
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &t); err != nil || t.AccessToken == "" {
		return "", errors.New("keycloak: the admin token response has no access token")
	}
	a.token, a.expires = t.AccessToken, a.now().Add(time.Duration(t.ExpiresIn)*time.Second)
	return a.token, nil
}

func (a *Admin) call(ctx context.Context, method, path string, body any) (int, error) {
	_, status, err := a.callBody(ctx, method, path, body)
	return status, err
}

// callBody is call that also returns the answer's body.
func (a *Admin) callBody(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	tok, err := a.bearer(ctx)
	if err != nil {
		return nil, 0, err
	}
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+"/admin/realms/"+url.PathEscape(a.realm)+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return send(a.http, req)
}

// EnsureOrganisation implements ports.Directory. A clinic's organisation is named by its slug, which
// is also its alias: Keycloak requires organisation names to be unique, and two clinics may share a
// display name (kept as the description) but never a slug. One that already exists (409) is what was
// wanted only when it is this clinic's own: a clash with another clinic's organisation is an error,
// not a quiet success.
func (a *Admin) EnsureOrganisation(ctx context.Context, clinic ids.ID, alias, displayName string) error {
	status, err := a.call(ctx, http.MethodPost, "/organizations", map[string]any{
		"name": alias, "alias": alias, "enabled": true, "description": displayName,
		"attributes": map[string][]string{"clinic_id": {clinic.String()}},
	})
	if err != nil {
		return err
	}
	switch status {
	case http.StatusCreated:
		return nil
	case http.StatusConflict:
		return a.ownOrganisation(ctx, clinic, alias)
	}
	return fmt.Errorf("keycloak: creating the organisation answered %d", status)
}

// ownOrganisation checks that the organisation with this alias is the one made for this clinic.
func (a *Admin) ownOrganisation(ctx context.Context, clinic ids.ID, alias string) error {
	b, status, err := a.callBody(ctx, http.MethodGet, "/organizations?exact=true&search="+url.QueryEscape(alias), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("keycloak: looking up the organisation answered %d", status)
	}
	var found []struct {
		ID    string `json:"id"`
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal(b, &found); err != nil {
		return fmt.Errorf("keycloak: the organisation list is not JSON: %w", err)
	}
	for _, o := range found {
		if o.Alias != alias {
			continue
		}
		b, status, err := a.callBody(ctx, http.MethodGet, "/organizations/"+url.PathEscape(o.ID), nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			return fmt.Errorf("keycloak: reading the organisation answered %d", status)
		}
		var one struct {
			Attributes map[string][]string `json:"attributes"`
		}
		if err := json.Unmarshal(b, &one); err != nil {
			return fmt.Errorf("keycloak: the organisation is not JSON: %w", err)
		}
		if slices.Contains(one.Attributes["clinic_id"], clinic.String()) {
			return nil
		}
		return errors.New("keycloak: an organisation with that name exists for another clinic")
	}
	return errors.New("keycloak: the organisation conflicts with an existing one but none has this alias")
}

// SetEnabled implements ports.Directory. Keycloak accepts a partial representation on update.
func (a *Admin) SetEnabled(ctx context.Context, subject string, enabled bool) error {
	if subject == "" || strings.ContainsAny(subject, "/?#") {
		return errors.New("keycloak: not a Keycloak user id")
	}
	status, err := a.call(ctx, http.MethodPut, "/users/"+url.PathEscape(subject), map[string]any{"enabled": enabled})
	if err != nil {
		return err
	}
	if status == http.StatusNoContent || status == http.StatusOK {
		return nil
	}
	return fmt.Errorf("keycloak: changing the account answered %d", status)
}
