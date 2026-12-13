// Command console is the platform console: a separate binary with its own hostname and database
// role, so it cannot read clinical tables. It serves the operator's sign-in, the clinic list and
// view, creating a clinic and the health counts, and has commands to list the people who may use it.
//
//	console                         serve (the same as "console serve")
//	console operator add <keycloak-subject> <name>
//	console operator enable <keycloak-subject>
//	console operator disable <keycloak-subject>
//
// The configuration is the environment (see config.go and .env.example). Nothing is read from a file
// and nothing is printed that is secret.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

const usage = `usage:
  console [serve]
  console operator add <keycloak-subject> <name>
  console operator enable <keycloak-subject>
  console operator disable <keycloak-subject>
`

// run is main with its inputs passed in, so it can be tested. It returns the exit status.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		args = []string{"serve"}
	}
	switch args[0] {
	case "serve":
		if len(args) != 1 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		return serve(ctx, getenv, stderr)
	case "operator":
		return operatorCommand(ctx, args[1:], getenv, stdout, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
}

// operatorCommand lists or changes who may use the console. It needs the database only.
func operatorCommand(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	// add takes the subject and then the name, which may be several words.
	ok := len(args) > 0 && ((args[0] == "add" && len(args) >= 3) || ((args[0] == "enable" || args[0] == "disable") && len(args) == 2))
	if !ok {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cfg, err := load(getenv, needDatabase)
	if err != nil {
		fmt.Fprintf(stderr, "console: %v\n", err)
		return 2
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(stderr, "console: cannot use the database address: %v\n", errors.Unwrap(err))
		return 1
	}
	defer pool.Close()
	mod, err := wiring.Tenancy(wiring.TenancyDeps{Console: &tenancy.ConsoleDeps{Pool: pool}})
	if err != nil {
		fmt.Fprintf(stderr, "console: %v\n", err)
		return 1
	}
	ops := mod.Operators()
	switch args[0] {
	case "add":
		_, err = ops.Add(ctx, args[1], strings.Join(args[2:], " "))
	case "enable":
		err = ops.Enable(ctx, args[1])
	case "disable":
		err = ops.Disable(ctx, args[1])
	}
	switch {
	case errors.Is(err, tenancy.ErrOperatorExists):
		fmt.Fprintln(stderr, "console: that Keycloak account is already listed")
		return 1
	case errors.Is(err, tenancy.ErrNotFound):
		fmt.Fprintln(stderr, "console: no operator is listed for that Keycloak account")
		return 1
	case err != nil:
		fmt.Fprintf(stderr, "console: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s: done\n", args[0])
	return 0
}

func serve(ctx context.Context, getenv func(string) string, stderr io.Writer) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	cfg, err := load(getenv, needAll)
	if err != nil {
		fmt.Fprintf(stderr, "console: %v\n", err)
		return 2
	}
	h, jobs, closeAll, err := build(ctx, cfg, log)
	if err != nil {
		fmt.Fprintf(stderr, "console: %v\n", err)
		return 1
	}
	defer closeAll()

	// The billing-day batch and the late-payment clock run beside the server, and stop with it.
	jobsCtx, stopJobs := context.WithCancel(ctx)
	jobsDone := make(chan struct{})
	alertsDone := make(chan struct{})
	go func() { defer close(jobsDone); runJobs(jobsCtx, jobs, jobsEvery, log) }()
	go func() { defer close(alertsDone); runAlerts(jobsCtx, jobs, alertsEvery, log) }()
	defer func() { stopJobs(); <-jobsDone; <-alertsDone }()

	srv := &http.Server{
		Addr: cfg.Addr, Handler: h,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("console listening", "addr", cfg.Addr)
	select {
	case err := <-errc:
		log.Error("console stopped", "error", err)
		return 1
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), cfg.ShutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Error("console did not stop cleanly", "error", err)
		return 1
	}
	return 0
}

// build wires the console from its configuration. It is separate from serve so a test can build the
// handler without listening.
func build(ctx context.Context, cfg config, log *slog.Logger) (http.Handler, tenancy.ConsoleJobs, func(), error) {
	hasher, err := crypto.NewKeyedHasher(cfg.HashKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("AFYA_HASH_KEY: %w", err)
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot use the database address: %w", errors.Unwrap(err))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, nil, nil, errors.New("cannot reach the database")
	}
	fail := func(err error) (http.Handler, tenancy.ConsoleJobs, func(), error) {
		pool.Close()
		return nil, nil, nil, err
	}

	keycloak, err := identity.NewKeycloak(identity.KeycloakConfig{
		Issuer: cfg.KeycloakIssuer, ClientID: cfg.KeycloakClientID, ClientSecret: cfg.KeycloakClientSecret, RedirectURI: cfg.KeycloakRedirectURI,
	})
	if err != nil {
		return fail(err)
	}
	vault, err := tenancy.NewInfisicalVault(tenancy.InfisicalConfig{
		BaseURL: cfg.InfisicalURL, ClientID: cfg.InfisicalClientID, ClientSecret: cfg.InfisicalClientSecret,
		ProjectID: cfg.InfisicalProject, Environment: cfg.InfisicalEnvironment, SecretPath: cfg.InfisicalPath,
	})
	if err != nil {
		return fail(err)
	}
	staffAdmin, err := identity.NewKeycloakAdmin(identity.KeycloakAdminConfig{
		Issuer: cfg.StaffKeycloakIssuer, ClientID: cfg.StaffKeycloakAdminID, ClientSecret: cfg.StaffKeycloakAdminSecret,
	})
	if err != nil {
		return fail(err)
	}
	// The audit module is given the console's pool: the console only ever writes the platform's own
	// chain, through audit.record_platform, in the transaction of the action it describes.
	trail, err := audit.New(audit.Deps{Pool: pool, Hasher: hasher, Log: log})
	if err != nil {
		return fail(err)
	}
	// Setting a clinic up needs Identity's provisioner, which needs the clinic's key from Tenancy,
	// which needs the provisioner: Tenancy gets it empty and it is filled in below.
	late := &wiring.LateProvisioner{}
	mod, err := wiring.Tenancy(wiring.TenancyDeps{
		Log: log, Vault: vault,
		// The registry's read side, on the console's pool: it reads the clinic's key to seal the owner's
		// address. Its public routes are not mounted here.
		API: &tenancy.APIDeps{Pool: pool, BaseURL: cfg.ClinicWebBase},
		Console: &tenancy.ConsoleDeps{
			Pool:     pool,
			Identity: wiring.IdentityProvisioner(late),
			SignIn:   &tenancy.SignInDeps{OIDC: wiring.ConsoleOIDC(keycloak), Facts: wiring.ConsoleFacts(trail.Audit()), Hasher: hasher, WebBase: cfg.WebBase},
			// Every module that has something to say about a clinic being ready to open. Identity's is
			// the owner; the others join as their modules are built (ADR 0013).
			Readiness: []tenancy.ReadinessSource{wiring.IdentityReadiness(late)},
		},
	})
	if err != nil {
		return fail(err)
	}
	prov, err := wiring.ConsoleProvisioner(wiring.ConsoleProvisionerDeps{
		Pool: pool, Hasher: hasher, Directory: staffAdmin, Tenancy: mod.Tenancy(), WebBase: cfg.ClinicWebBase,
		// No Mailer: Messaging is not built, so the owner's link is shown to the operator (ADR 0012).
	})
	if err != nil {
		return fail(err)
	}
	late.Set(prov)
	return wiring.ConsoleHandler(log, mod), mod.Jobs(), pool.Close, nil
}
