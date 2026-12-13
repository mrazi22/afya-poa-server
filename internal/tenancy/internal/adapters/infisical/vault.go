// Package infisical keeps the clinic keys in Infisical (design: Tenancy_Console v0.4, item 15). It
// implements ports.Vault over Infisical's HTTP API (v3 raw secrets endpoints, Universal Auth login).
//
// A clinic key is 32 random bytes, stored as one secret per clinic and version, named
// CLINIC_KEY_<clinic id, 32 hex>_V<version>, with the value base64 encoded. The key is never put in
// an error, a log line or a URL: the only place it travels is the body of the request that creates
// it and the body of the response that returns it.
package infisical

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// KeySize is the size of a clinic key in bytes (AES-256).
const KeySize = 32

// Config says where the keys are and how to log in.
type Config struct {
	BaseURL      string // https://infisical.example (http only for localhost)
	ClientID     string // Universal Auth machine identity
	ClientSecret string
	ProjectID    string
	Environment  string // the environment slug, such as "prod"
	SecretPath   string // the folder the keys live in; empty means "/"
	HTTP         *http.Client
	Now          func() time.Time
}

// Vault implements ports.Vault.
type Vault struct {
	cfg Config

	mu      sync.Mutex
	token   string
	expires time.Time
}

var _ ports.Vault = (*Vault)(nil)

// New checks the configuration and returns a Vault. It does not contact Infisical.
func New(cfg Config) (*Vault, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLocal(u.Hostname()))) {
		return nil, errors.New("infisical: BaseURL must be an https address (http only for localhost)")
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.ProjectID == "" || cfg.Environment == "" {
		return nil, errors.New("infisical: ClientID, ClientSecret, ProjectID and Environment are all required")
	}
	if cfg.SecretPath == "" {
		cfg.SecretPath = "/"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Vault{cfg: cfg}, nil
}

func isLocal(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }

// SecretName is the name of one clinic's key version in Infisical.
func SecretName(clinic ids.ID, version int) string {
	return fmt.Sprintf("CLINIC_KEY_%s_V%d", strings.ReplaceAll(clinic.String(), "-", ""), version)
}

// Get implements ports.Vault.
func (v *Vault) Get(ctx context.Context, clinic ids.ID, version int) ([]byte, error) {
	if version < 1 {
		return nil, ports.ErrKeyNotFound
	}
	status, body, err := v.do(ctx, http.MethodGet, "/api/v3/secrets/raw/"+SecretName(clinic, version)+"?"+v.query().Encode(), nil)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound && isSecretNotFound(body):
		return nil, ports.ErrKeyNotFound
	case status != http.StatusOK:
		return nil, statusError("read a key", status, body)
	}
	var out struct {
		Secret struct {
			SecretValue string `json:"secretValue"`
		} `json:"secret"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, errors.New("infisical: the answer for a key could not be read")
	}
	key, err := base64.StdEncoding.DecodeString(out.Secret.SecretValue)
	if err != nil || len(key) != KeySize {
		return nil, errors.New("infisical: the stored key is not 32 bytes of base64")
	}
	return key, nil
}

// Create implements ports.Vault. Infisical's documentation does not say what a second create of one
// name answers, so this never relies on it: it reads first, creates, and on any failure reads again,
// and only a read that finds the key makes a failed create a success.
func (v *Vault) Create(ctx context.Context, clinic ids.ID, version int) error {
	if version < 1 {
		return errors.New("infisical: key versions start at 1")
	}
	if _, err := v.Get(ctx, clinic, version); err == nil {
		return nil
	} else if !errors.Is(err, ports.ErrKeyNotFound) {
		return err
	}
	key := make([]byte, KeySize)
	if _, err := crand.Read(key); err != nil {
		return fmt.Errorf("infisical: make a key: %w", err)
	}
	payload, err := json.Marshal(map[string]string{
		"workspaceId": v.cfg.ProjectID,
		"environment": v.cfg.Environment,
		"secretPath":  v.cfg.SecretPath,
		"secretValue": base64.StdEncoding.EncodeToString(key),
		"type":        "shared",
	})
	if err != nil {
		return err
	}
	status, body, postErr := v.do(ctx, http.MethodPost, "/api/v3/secrets/raw/"+SecretName(clinic, version), payload)
	if postErr == nil && status >= 200 && status < 300 {
		return nil
	}
	// Someone else may have made it between the read and the create.
	if _, err := v.Get(ctx, clinic, version); err == nil {
		return nil
	}
	if postErr != nil {
		return postErr
	}
	return statusError("create a key", status, body)
}

// Destroy implements ports.Vault: it deletes the secret. A secret that is not there is gone already, which
// is what the caller wanted, so that is success; any other answer is an error and the key may still exist.
func (v *Vault) Destroy(ctx context.Context, clinic ids.ID, version int) error {
	if version < 1 {
		return errors.New("infisical: key versions start at 1")
	}
	payload, err := json.Marshal(map[string]string{
		"workspaceId": v.cfg.ProjectID,
		"environment": v.cfg.Environment,
		"secretPath":  v.cfg.SecretPath,
		"type":        "shared",
	})
	if err != nil {
		return err
	}
	status, body, err := v.do(ctx, http.MethodDelete, "/api/v3/secrets/raw/"+SecretName(clinic, version), payload)
	if err != nil {
		return err
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound && (isSecretNotFound(body) || isDeleteNotFound(body)):
		return nil
	}
	return statusError("destroy a key", status, body)
}

// isSecretNotFound tells "this secret does not exist" from the other 404s Infisical gives: an unknown
// route (a server without this API version), a folder or environment that is not there, a project that
// is not there. Those are mistakes in the setup and must not read as "make the key": the real server's
// words for a missing secret are "Secret with name '...' not found".
func isSecretNotFound(body []byte) bool {
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &m)
	return strings.HasPrefix(m.Message, "Secret with name ") && strings.HasSuffix(m.Message, " not found")
}

// isDeleteNotFound is the other words the real server uses when a delete finds no such secret ("Secret not
// found", seen against Infisical running locally). It is exactly that sentence: a missing folder, environment
// or project has its own words and stays an error.
func isDeleteNotFound(body []byte) bool {
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &m)
	return m.Message == "Secret not found"
}

func (v *Vault) query() url.Values {
	return url.Values{"workspaceId": {v.cfg.ProjectID}, "environment": {v.cfg.Environment}, "secretPath": {v.cfg.SecretPath}}
}

// statusError describes a refusal without echoing the body, which is the server's text and is not
// needed to act on.
func statusError(what string, status int, body []byte) error {
	var m struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &m)
	msg := m.Message
	if len(msg) > 120 {
		msg = msg[:120]
	}
	return fmt.Errorf("infisical: could not %s: status %d %s", what, status, strings.Map(printable, msg))
}

func printable(r rune) rune {
	if r < 0x20 || r == 0x7f {
		return ' '
	}
	return r
}

// do sends an authorised request, logging in first if needed and once more if the token is refused.
func (v *Vault) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := v.login(ctx, attempt > 0)
		if err != nil {
			return 0, nil, err
		}
		status, out, err := v.send(ctx, method, path, tok, body)
		if err != nil {
			return 0, nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		return status, out, nil
	}
}

func (v *Vault) send(ctx context.Context, method, path, token string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, v.cfg.BaseURL+path, rd)
	if err != nil {
		return 0, nil, errors.New("infisical: build a request")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := v.cfg.HTTP.Do(req)
	if err != nil {
		// The URL error text carries the address, never a key (keys are not in URLs).
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, fmt.Errorf("infisical: the secrets store could not be reached: %w", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, errors.New("infisical: the answer could not be read")
	}
	return resp.StatusCode, out, nil
}

func (v *Vault) login(ctx context.Context, force bool) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !force && v.token != "" && v.cfg.Now().Before(v.expires) {
		return v.token, nil
	}
	payload, _ := json.Marshal(map[string]string{"clientId": v.cfg.ClientID, "clientSecret": v.cfg.ClientSecret})
	status, body, err := v.send(ctx, http.MethodPost, "/api/v1/auth/universal-auth/login", "", payload)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", statusError("log in", status, body)
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int    `json:"expiresIn"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", errors.New("infisical: the login answer could not be read")
	}
	life := time.Duration(out.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Minute
	}
	v.token = out.AccessToken
	v.expires = v.cfg.Now().Add(life - life/10) // renew before it runs out
	return v.token, nil
}
