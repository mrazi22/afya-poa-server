// Command migrate applies every module's migrations, in dependency order (tenancy first).
//
// It reads the database address from DATABASE_URL (see .env.example). `task migrate` runs it
// against the local database.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

func main() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "migrate: DATABASE_URL is not set (see .env.example)")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	sources := wiring.Migrations()
	if err := db.Migrate(ctx, dsn, sources); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("migrate: database reached, %d module(s) up to date\n", len(sources))
}
