// Package tenant carries "which clinic is this request for" and runs database work inside that
// clinic's row-level security.
//
// The rule it enforces: a module's queries on clinic tables run in a transaction opened by InTx,
// which tells Postgres the clinic with set_config('app.clinic_id', ..., true) (true = for this
// transaction only, so a pooled connection never carries one request's clinic into the next).
// The row-level-security policy every clinic table has (see the tenancy module's first migration)
// then shows only that clinic's rows. Nothing else in the code base sets app.clinic_id: the
// architecture tests fail the build if anything does.
//
// Requests, webhooks and jobs all go the same way: find the clinic first (from the session, the
// entry link, a callback token or a queue row), put it in the context with With, then call InTx.
package tenant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The alert names these errors log under (the key "alert"), for whoever watches the logs.
const (
	AlertMissingContext = "missing_tenant_context"
	AlertContextChanged = "tenant_context_changed"
)

// Errors returned by this package.
var (
	// ErrNoTenant means InTx was called with a context that has no clinic. Nothing was run.
	ErrNoTenant = errors.New("tenant: no clinic in the context")

	// ErrContextChanged means the transaction's clinic setting was altered while the function ran,
	// so the function may have worked on another clinic's rows. The transaction is rolled back.
	ErrContextChanged = errors.New("tenant: the clinic setting changed during the transaction")

	// ErrUnsafeRole means the database user the application connected as can skip row-level security.
	ErrUnsafeRole = errors.New("tenant: the database user can bypass row-level security")
)

// setting is the name of the Postgres setting the row-level-security policies read, through
// tenancy.current_clinic(). Only this package may write it.
const setting = "app.clinic_id"

type ctxKey struct{}

// With returns a context that belongs to clinic. The zero id is the same as no clinic.
func With(ctx context.Context, clinic ids.ID) context.Context {
	return context.WithValue(ctx, ctxKey{}, clinic)
}

// From returns the clinic the context belongs to, and false when there is none.
func From(ctx context.Context) (ids.ID, bool) {
	clinic, ok := ctx.Value(ctxKey{}).(ids.ID)
	return clinic, ok && !clinic.IsZero()
}

// InTx runs fn in one transaction that belongs to the clinic in ctx: it commits if fn returns nil
// and rolls back if fn returns an error or panics, like db.InTx. Every query fn makes on a clinic
// table sees only that clinic's rows, and cannot write rows for another clinic.
//
// If ctx has no clinic it returns ErrNoTenant without touching the database. If fn changes the
// clinic setting, the transaction is rolled back and the error is ErrContextChanged.
func InTx(ctx context.Context, b db.Beginner, fn func(tx pgx.Tx) error) error {
	clinic, ok := From(ctx)
	if !ok {
		// Design section 10: "any missing-context error" is an alert. The row-level security already answers it
		// with no rows, so nothing leaks; the line is what tells a person that a route forgot the clinic.
		slog.ErrorContext(ctx, "tenant: a database call was made with no clinic in the context", "alert", AlertMissingContext, "runbook", "docs/runbooks/missing-tenant-context.md")
		return ErrNoTenant
	}
	want := clinic.String()
	return db.InTx(ctx, b, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('`+setting+`', $1, true)`, want); err != nil {
			return fmt.Errorf("tenant: set the clinic: %w", err)
		}
		if err := fn(tx); err != nil {
			return err
		}
		var got string
		if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('`+setting+`', true), '')`).Scan(&got); err != nil {
			return fmt.Errorf("tenant: check the clinic: %w", err)
		}
		if got != want {
			slog.ErrorContext(ctx, "tenant: the clinic setting changed during a transaction", "alert", AlertContextChanged, "clinic", want, "runbook", "docs/runbooks/missing-tenant-context.md")
			return ErrContextChanged
		}
		return nil
	})
}

// VerifyAppRole checks that the database user q is connected as can be held to row-level security:
// it is not a superuser, does not have BYPASSRLS, and is a member of app_role (the role the
// policies are written for). Call it once when the API starts and refuse to serve if it fails: with
// a table owner's or a superuser's connection the isolation would silently not apply.
//
// It looks at the role in effect now (current_user), so it sees through SET ROLE.
func VerifyAppRole(ctx context.Context, q db.DBTX) error {
	var user string
	var super, bypass, member bool
	err := q.QueryRow(ctx, `
		SELECT r.rolname, r.rolsuper, r.rolbypassrls,
		       coalesce((SELECT pg_has_role(r.oid, a.oid, 'MEMBER') FROM pg_roles a WHERE a.rolname = 'app_role'), false)
		  FROM pg_roles r
		 WHERE r.rolname = current_user`).Scan(&user, &super, &bypass, &member)
	if err != nil {
		return fmt.Errorf("tenant: look up the database user: %w", err)
	}
	switch {
	case super:
		return fmt.Errorf("%w: %q is a superuser", ErrUnsafeRole, user)
	case bypass:
		return fmt.Errorf("%w: %q has BYPASSRLS", ErrUnsafeRole, user)
	case !member:
		return fmt.Errorf("%w: %q is not a member of app_role, so no policy applies to it", ErrUnsafeRole, user)
	}
	return nil
}
