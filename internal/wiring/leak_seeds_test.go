package wiring_test

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// leakSeeds gives the generated cross-clinic test one valid row for each clinic table, keyed
// "schema.table". A module adds an entry in the same change that adds its table, for example
//
//	"payments.payment": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
//		_, err := tx.Exec(ctx, `INSERT INTO payments.payment (id, clinic_id, ...) VALUES ($1, $2, ...)`, ids.New(), clinic, ...)
//		return err
//	},
//
// The function runs as the database owner, so it may insert parent rows first. A clinic table
// without an entry fails TestEveryClinicTableHasALeakTest.
var leakSeeds = map[string]testkit.LeakSeed{
	// The suite rolls the seed back with everything else it does, so the trail keeps nothing.
	"audit.entry": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			VALUES ($1, 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', $2, 'CLINICAL')`,
			clinic, ids.New())
		return err
	},
}
