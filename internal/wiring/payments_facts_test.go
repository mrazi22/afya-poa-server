package wiring_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// The adapter that gives Payments its audit trail records the right action about the right subject, as the person
// acting, in the caller's transaction. The module's own tests use a stand-in, because a module's tests cannot import
// another module.
func TestPaymentsFactsAreRecordedInTheAuditTrailAboutTheRightSubjects(t *testing.T) {
	pool, _ := migratedPool(t)
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := wiring.Audit(audit.Deps{Pool: pool, Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	facts := wiring.PaymentFacts(mod.Audit())

	clinic, staff := ids.New(), ids.New()
	ctx := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: staff, Role: "admin", Clinic: clinic, SessionID: ids.New()})
	ctx = principal.WithRequest(ctx, principal.Request{ID: ids.New()})
	ctx = tenant.With(ctx, clinic)
	payment, refund := ids.New(), ids.New()

	inRolledBackTx(t, pool, func(txCtx context.Context, tx pgx.Tx) {
		actAs(t, txCtx, tx, "app_role", clinic)
		for _, f := range []func() error{
			func() error { return facts.PaymentConfirmed(ctx, tx, payment) },
			func() error { return facts.PaymentWaived(ctx, tx, payment) },
			func() error { return facts.RefundRequested(ctx, tx, refund) },
		} {
			if err := f(); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := tx.Query(txCtx, `SELECT action, category, retention, subject_kind, subject_id::text, actor_kind, actor_id::text FROM audit.entry ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		type entry struct{ action, category, retention, kind, subject, actor, actorID string }
		got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (entry, error) {
			var e entry
			err := r.Scan(&e.action, &e.category, &e.retention, &e.kind, &e.subject, &e.actor, &e.actorID)
			return e, err
		})
		if err != nil {
			t.Fatal(err)
		}
		want := []entry{
			{"payments.payment.confirmed", "CHANGE", "FINANCIAL", "payment", payment.String(), "STAFF", staff.String()},
			{"payments.payment.waived", "CHANGE", "FINANCIAL", "payment", payment.String(), "STAFF", staff.String()},
			{"payments.refund.requested", "CHANGE", "FINANCIAL", "refund", refund.String(), "STAFF", staff.String()},
		}
		if len(got) != len(want) {
			t.Fatalf("%d entries, want %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("entry %d: %+v, want %+v", i, got[i], want[i])
			}
		}
	})
}
