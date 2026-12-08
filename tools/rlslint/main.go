// Command rlslint is the build-time check that keeps clinics apart. It connects to a freshly
// migrated database and fails (exit 1) if any table in a module's schema is missing the
// protection: forced row-level security on a clinic table, or a place on the reviewed lists in
// internal/wiring/rls.go. See package internal/platform/rls for the rules.
//
// It reads the database address from DATABASE_URL, like cmd/migrate, so run `task migrate` first.
// CI runs it right after migrating a fresh database; `task rls:check` runs it locally.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/rls"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

func main() {
	os.Exit(run())
}

func run() int {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "rlslint: DATABASE_URL is not set (see .env.example)")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rlslint: connect: %v\n", err)
		return 2
	}
	defer conn.Close(context.WithoutCancel(ctx))

	report, err := rls.Check(ctx, conn, wiring.RLSPolicy())
	if err != nil {
		fmt.Fprintf(os.Stderr, "rlslint: %v\n", err)
		return 2
	}
	for _, v := range report.Violations {
		fmt.Fprintln(os.Stderr, v)
	}
	if len(report.Violations) > 0 {
		fmt.Fprintf(os.Stderr, "rlslint: %d violation(s) in %d table(s)\n", len(report.Violations), report.Checked)
		return 1
	}
	fmt.Printf("rlslint: %d table(s) checked, no violations\n", report.Checked)
	return 0
}
