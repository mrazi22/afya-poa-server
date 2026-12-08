package db_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

func TestInTx(t *testing.T) {
	ctx := context.Background()
	pool, schema := testkit.Postgres(t)
	table := fmt.Sprintf(`"%s".t`, schema)
	if _, err := pool.Exec(ctx, `CREATE TABLE `+table+` (n int)`); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	insert := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+table+` VALUES (1)`)
		return err
	}

	t.Run("commits when the function succeeds", func(t *testing.T) {
		before := count()
		if err := db.InTx(ctx, pool, insert); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != before+1 {
			t.Errorf("rows = %d, want %d", got, before+1)
		}
	})

	t.Run("rolls back and returns the error when the function fails", func(t *testing.T) {
		before := count()
		boom := errors.New("boom")
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			if err := insert(tx); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		if got := count(); got != before {
			t.Errorf("rows = %d, want %d: the insert was not rolled back", got, before)
		}
	})

	t.Run("rolls back and re-panics when the function panics", func(t *testing.T) {
		before := count()
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the panic was swallowed")
				}
			}()
			_ = db.InTx(ctx, pool, func(tx pgx.Tx) error {
				_ = insert(tx)
				panic("oops")
			})
		}()
		if got := count(); got != before {
			t.Errorf("rows = %d, want %d: the insert was not rolled back", got, before)
		}
		if pool.Stat().AcquiredConns() != 0 {
			t.Errorf("%d connections still held after the panic", pool.Stat().AcquiredConns())
		}
	})

	t.Run("a cancelled context stops it before anything is written", func(t *testing.T) {
		before := count()
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := db.InTx(cctx, pool, insert); err == nil {
			t.Error("want an error for a cancelled context")
		}
		if got := count(); got != before {
			t.Errorf("rows = %d, want %d", got, before)
		}
	})
}
