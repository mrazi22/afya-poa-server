package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// config is everything the console process reads from its environment, once, at start. Nothing is
// read later and nothing has a default that would be unsafe: a missing secret stops the process.
type config struct {
	// DatabaseURL logs in as the console's role (a member of console_role), never the owner's.
	DatabaseURL string
	Addr        string
	// WebBase is the console web app's address: where the browser lands after sign-in and the only
	// Origin that may change anything.
	WebBase string
	// HashKey keys the hashes that stand in for cookies and addresses.
	HashKey []byte

	KeycloakIssuer       string
	KeycloakClientID     string
	KeycloakClientSecret string
	KeycloakRedirectURI  string

	// The staff realm, where clinics get an organisation, and the service-account client that makes it.
	StaffKeycloakIssuer      string
	StaffKeycloakAdminID     string
	StaffKeycloakAdminSecret string
	// ClinicWebBase is the clinics' web app's address: where the owner's invitation link points.
	ClinicWebBase string

	InfisicalURL          string
	InfisicalClientID     string
	InfisicalClientSecret string
	InfisicalProject      string
	InfisicalEnvironment  string
	InfisicalPath         string

	ShutdownGrace time.Duration
}

// load reads the configuration. what says which commands need which part: the operator commands need
// the database alone; serving needs everything.
func load(getenv func(string) string, what need) (config, error) {
	var missing []string
	get := func(name string, required bool) string {
		v := strings.TrimSpace(getenv(name))
		if v == "" && required {
			missing = append(missing, name)
		}
		return v
	}
	c := config{
		DatabaseURL:   get("CONSOLE_DATABASE_URL", true),
		Addr:          get("CONSOLE_ADDR", false),
		ShutdownGrace: 15 * time.Second,
	}
	if c.Addr == "" {
		c.Addr = ":8081"
	}
	if what == needDatabase {
		return c, requireAll(missing)
	}
	c.WebBase = get("CONSOLE_WEB_BASE", true)
	key := get("AFYA_HASH_KEY", true)
	c.KeycloakIssuer = get("CONSOLE_KEYCLOAK_ISSUER", true)
	c.KeycloakClientID = get("CONSOLE_KEYCLOAK_CLIENT_ID", true)
	c.KeycloakClientSecret = get("CONSOLE_KEYCLOAK_CLIENT_SECRET", true)
	c.KeycloakRedirectURI = get("CONSOLE_KEYCLOAK_REDIRECT_URI", true)
	c.StaffKeycloakIssuer = get("CONSOLE_STAFF_KEYCLOAK_ISSUER", true)
	c.StaffKeycloakAdminID = get("CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_ID", true)
	c.StaffKeycloakAdminSecret = get("CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_SECRET", true)
	c.ClinicWebBase = get("AFYA_WEB_BASE", true)
	c.InfisicalURL = get("INFISICAL_URL", true)
	c.InfisicalClientID = get("INFISICAL_CLIENT_ID", true)
	c.InfisicalClientSecret = get("INFISICAL_CLIENT_SECRET", true)
	c.InfisicalProject = get("INFISICAL_PROJECT_ID", true)
	c.InfisicalEnvironment = get("INFISICAL_ENVIRONMENT", true)
	c.InfisicalPath = get("INFISICAL_SECRET_PATH", false)
	if err := requireAll(missing); err != nil {
		return c, err
	}
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return c, errors.New("AFYA_HASH_KEY must be base64 (standard encoding)")
	}
	c.HashKey = raw
	return c, nil
}

// need says how much of the configuration a command uses.
type need int

const (
	needDatabase need = iota
	needAll
)

func requireAll(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("these environment variables are not set: %s", strings.Join(missing, ", "))
}
