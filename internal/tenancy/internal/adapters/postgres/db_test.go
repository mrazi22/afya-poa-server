package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// pgError returns the Postgres error inside err, or nil.
func pgError(err error) *pgconn.PgError {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg
	}
	return nil
}

// refused fails the test unless err is Postgres refusing for lack of a privilege.
func refused(t *testing.T, what string, err error) {
	t.Helper()
	if pg := pgError(err); pg == nil || pg.Code != "42501" {
		t.Errorf("%s: err = %v, want permission denied", what, err)
	}
}

// two creates clinics a and b through the console.
func (e env) two(t *testing.T) (a, b domain.Clinic) {
	t.Helper()
	a, b = clinic(t, "alpha"), clinic(t, "beta")
	e.clean(t, a.ID, b.ID)
	console := e.consoleStore(t)
	for _, c := range []domain.Clinic{a, b} {
		if _, err := console.Create(context.Background(), c, "platform:test"); err != nil {
			t.Fatal(err)
		}
	}
	return a, b
}

func TestTheAPIRoleSeesOnlyItsOwnClinicAndNotTheOwnersAddress(t *testing.T) {
	e := newEnv(t)
	a, b := e.two(t)
	ctx := context.Background()

	var seen []ids.ID
	err := tenant.InTx(tenant.With(ctx, a.ID), e.app, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT clinic_id FROM tenancy.clinic WHERE clinic_id IN ($1, $2)`, a.ID, b.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id ids.ID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			seen = append(seen, id)
		}
		return rows.Err()
	})
	if err != nil || len(seen) != 1 || seen[0] != a.ID {
		t.Errorf("clinic A saw %v, %v; want only itself", seen, err)
	}

	err = tenant.InTx(tenant.With(ctx, a.ID), e.app, func(tx pgx.Tx) error {
		var s string
		return tx.QueryRow(ctx, `SELECT owner_email FROM tenancy.clinic WHERE clinic_id = $1`, a.ID).Scan(&s)
	})
	refused(t, "reading owner_email as the API", err)

	var n int
	if err := e.app.QueryRow(ctx, `SELECT count(*) FROM tenancy.clinic`).Scan(&n); err != nil || n != 0 {
		t.Errorf("with no clinic context the API saw %d clinics, %v", n, err)
	}
}

func TestTheAPIRoleCannotChangeTheRegistry(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()
	for what, sql := range map[string]string{
		"insert a clinic":         `INSERT INTO tenancy.clinic (clinic_id, slug, kind, legal_name, display_name) VALUES (gen_random_uuid(), 'sneaky-one', 'DEMO', 'x', 'x')`,
		"rename a clinic":         `UPDATE tenancy.clinic SET display_name = 'x'`,
		"change a status":         `UPDATE tenancy.clinic SET status = 'ACTIVE'`,
		"delete a clinic":         `DELETE FROM tenancy.clinic`,
		"add a key":               `INSERT INTO tenancy.clinic_key (clinic_id, version, status) SELECT clinic_id, 9, 'ROTATED' FROM tenancy.clinic`,
		"destroy a key":           `UPDATE tenancy.clinic_key SET status = 'DESTROYED', destroyed_at = now()`,
		"rewrite history":         `UPDATE tenancy.status_history SET actor = 'someone else'`,
		"finish a step":           `UPDATE tenancy.provision_step SET status = 'DONE'`,
		"read the reserved words": `SELECT * FROM tenancy.slug_reserved`,
		"write the outbox":        `INSERT INTO tenancy.outbox (id, clinic_id, type, payload, occurred_at, next_attempt_at) VALUES (gen_random_uuid(), gen_random_uuid(), 'x.y', '{}', now(), now())`,
	} {
		err := tenant.InTx(tenant.With(ctx, a.ID), e.app, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		})
		refused(t, what, err)
	}
}

func TestFindingAClinicByAddressNeedsNoContextAndCannotListClinics(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()

	rows, err := e.app.Query(ctx, `SELECT * FROM tenancy.resolve_slug($1)`, a.Slug.String())
	if err != nil {
		t.Fatal(err)
	}
	cols := rows.FieldDescriptions()
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if n != 1 || !slices.Equal(names, []string{"clinic_id", "kind", "status", "display_name", "public_phone"}) {
		t.Errorf("rows %d, columns %v: it must answer one clinic with the public fields only", n, names)
	}

	for _, probe := range []string{"%", "_", "", "*", "alpha-%", "' OR '1'='1"} {
		var count int
		if err := e.app.QueryRow(ctx, `SELECT count(*) FROM tenancy.resolve_slug($1)`, probe).Scan(&count); err != nil || count != 0 {
			t.Errorf("resolve_slug(%q) found %d clinics, %v: it must match one exact address", probe, count, err)
		}
	}
}

func TestTheResolverRoleCanReadOnlyTheFewColumnsItNeeds(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var login, super, bypass, createRole bool
	if err := e.owner.QueryRow(ctx, `SELECT rolcanlogin, rolsuper, rolbypassrls, rolcreaterole FROM pg_roles WHERE rolname = 'tenancy_resolver'`).
		Scan(&login, &super, &bypass, &createRole); err != nil {
		t.Fatal(err)
	}
	if login || super || bypass || createRole {
		t.Errorf("tenancy_resolver: login %v, superuser %v, bypassrls %v, createrole %v; it must have none", login, super, bypass, createRole)
	}
	can := func(sql string, args ...any) bool {
		var ok bool
		if err := e.owner.QueryRow(ctx, sql, args...).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, col := range []string{"clinic_id", "slug", "kind", "status", "display_name", "public_phone"} {
		if !can(`SELECT has_column_privilege('tenancy_resolver', 'tenancy.clinic', $1, 'SELECT')`, col) {
			t.Errorf("tenancy_resolver cannot read %s", col)
		}
	}
	for _, col := range []string{"legal_name", "address", "contact_email", "owner_email", "tax_pin", "facility_reg_no", "status_reason"} {
		if can(`SELECT has_column_privilege('tenancy_resolver', 'tenancy.clinic', $1, 'SELECT')`, col) {
			t.Errorf("tenancy_resolver can read %s", col)
		}
	}
	for _, table := range []string{"clinic_key", "status_history", "provision_step", "slug_reserved", "outbox"} {
		if can(`SELECT has_table_privilege('tenancy_resolver', $1, 'SELECT')`, "tenancy."+table) {
			t.Errorf("tenancy_resolver can read %s", table)
		}
	}
	if can(`SELECT has_function_privilege('public', 'tenancy.resolve_slug(text)', 'EXECUTE')`) {
		t.Error("PUBLIC may execute resolve_slug")
	}
	if !can(`SELECT has_function_privilege('app_role', 'tenancy.resolve_slug(text)', 'EXECUTE')`) {
		t.Error("the API role may not execute resolve_slug")
	}
}

func TestTheStatusHistoryHoldsTheCreationAndCannotBeRewritten(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()

	var from *string
	var to, reason, actor string
	if err := e.owner.QueryRow(ctx, `SELECT from_status::text, to_status::text, reason, actor FROM tenancy.status_history WHERE clinic_id = $1`, a.ID).
		Scan(&from, &to, &reason, &actor); err != nil {
		t.Fatal(err)
	}
	if from != nil || to != "PENDING_SETUP" || reason != "CREATED" || actor != "platform:test" {
		t.Errorf("history = %v %s %s %s", from, to, reason, actor)
	}

	for what, run := range map[string]func(sql string) error{
		"console": func(sql string) error { _, err := e.console.Exec(ctx, sql); return err },
		"owner":   func(sql string) error { _, err := e.owner.Exec(ctx, sql); return err },
	} {
		for _, sql := range []string{
			`UPDATE tenancy.status_history SET actor = 'someone else'`,
			`DELETE FROM tenancy.status_history`,
			`TRUNCATE tenancy.status_history`,
		} {
			refused(t, what+": "+sql, run(sql))
		}
	}
	var actorNow string
	if err := e.owner.QueryRow(ctx, `SELECT actor FROM tenancy.status_history WHERE clinic_id = $1`, a.ID).Scan(&actorNow); err != nil || actorNow != "platform:test" {
		t.Errorf("history changed: %q, %v", actorNow, err)
	}
}

func TestAnAddressCannotBeChangedByAnyone(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()
	for what, pool := range map[string]*pgxpool.Pool{"owner": e.owner, "console": e.console} {
		_, err := pool.Exec(ctx, `UPDATE tenancy.clinic SET slug = 'new-address-here' WHERE clinic_id = $1`, a.ID)
		if pg := pgError(err); pg == nil || pg.ConstraintName != "clinic_slug_fixed" {
			t.Errorf("%s: err = %v, want clinic_slug_fixed", what, err)
		}
	}
	// Other columns still change.
	if _, err := e.console.Exec(ctx, `UPDATE tenancy.clinic SET display_name = 'Mercy Clinic Two' WHERE clinic_id = $1`, a.ID); err != nil {
		t.Errorf("a name change was refused: %v", err)
	}
}

func TestTheRegistryRefusesWhatItShouldWhoeverWrites(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()

	insert := func(slug, extraCols, extraVals string) error {
		id := ids.New()
		_, err := e.console.Exec(ctx, `INSERT INTO tenancy.clinic (clinic_id, slug, kind, legal_name, display_name`+extraCols+`)
			VALUES ($1, $2, 'DEMO', 'x', 'x'`+extraVals+`)`, id, slug)
		e.clean(t, id)
		return err
	}
	for slug, constraint := range map[string]string{
		"console":   "clinic_slug_reserved",
		"admin":     "clinic_slug_reserved",
		"ab":        "clinic_slug_check",
		"Has-Caps":  "clinic_slug_check",
		"-leading":  "clinic_slug_check",
		"has space": "clinic_slug_check",
	} {
		if pg := pgError(insert(slug, "", "")); pg == nil || pg.ConstraintName != constraint {
			t.Errorf("slug %q: err = %v, want %s", slug, pg, constraint)
		}
	}
	for what, cv := range map[string][2]string{
		"a phone that is not E.164":     {`, public_phone`, `, '0722000000'`},
		"a kind that is not known":      {`, status`, `, 'DREAMING'`},
		"a suspension with no reason":   {`, status`, `, 'SUSPENDED'`},
		"a reason without a suspension": {`, status_reason`, `, 'CAUSE'`},
		"a country that is lower case":  {`, country`, `, 'ke'`},
	} {
		if err := insert("check-"+ids.New().String()[24:], cv[0], cv[1]); err == nil {
			t.Errorf("%s was accepted", what)
		}
	}

	execErr := func(sql string, args ...any) error { _, err := e.console.Exec(ctx, sql, args...); return err }
	if execErr(`UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'NONPAYMENT', suspended_at = now() WHERE clinic_id = $1`, a.ID) != nil {
		t.Error("a suspension with a reason was refused")
	}
	if execErr(`UPDATE tenancy.clinic SET status = 'ACTIVE' WHERE clinic_id = $1`, a.ID) == nil {
		t.Error("a clinic left suspension but kept its reason")
	}
	// A deleted clinic's names are blanked and its address stays.
	if err := execErr(`UPDATE tenancy.clinic SET status = 'DELETED', status_reason = NULL, legal_name = '', display_name = '', deleted_at = now() WHERE clinic_id = $1`, a.ID); err != nil {
		t.Errorf("blanking a deleted clinic was refused: %v", err)
	}
	other := clinic(t, "taken")
	other.Slug = a.Slug
	e.clean(t, other.ID)
	if _, err := e.consoleStore(t).Create(ctx, other, "platform:test"); !errors.Is(err, domain.ErrSlugTaken) {
		t.Errorf("a deleted clinic's address was reused: %v", err)
	}
}

func TestAStepOrAKeyBreakingItsRulesIsRefused(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()
	execErr := func(sql string) error { _, err := e.console.Exec(ctx, sql, a.ID); return err }

	if execErr(`UPDATE tenancy.provision_step SET status = 'DONE', last_error = 'oops' WHERE clinic_id = $1 AND step = 'key'`) == nil {
		t.Error("a done step with an error was accepted")
	}
	if execErr(`UPDATE tenancy.provision_step SET last_error = repeat('x', 501) WHERE clinic_id = $1 AND step = 'key'`) == nil {
		t.Error("an error of 501 characters was accepted")
	}
	if execErr(`INSERT INTO tenancy.provision_step (clinic_id, step, status) VALUES ($1, 'Bad Step', 'PENDING')`) == nil {
		t.Error("a step with a bad name was accepted")
	}
	mustNil(t, execErr(`INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 1, 'ACTIVE')`))
	if execErr(`INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 2, 'ACTIVE')`) == nil {
		t.Error("a second active key was accepted")
	}
	if execErr(`INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 3, 'DESTROYED')`) == nil {
		t.Error("a destroyed key with no time of destruction was accepted")
	}
	if execErr(`INSERT INTO tenancy.clinic_key (clinic_id, version, status, destroyed_at) VALUES ($1, 4, 'ROTATED', now())`) == nil {
		t.Error("a rotated key with a time of destruction was accepted")
	}
	if execErr(`INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 0, 'ROTATED')`) == nil {
		t.Error("key version 0 was accepted")
	}
}

func TestTheEventCarriesIdsAndPublicFactsOnly(t *testing.T) {
	e := newEnv(t)
	a, _ := e.two(t)
	ctx := context.Background()
	ev := domain.ClinicCreated{ClinicID: a.ID, Slug: a.Slug.String(), Kind: a.Kind, Country: a.Country, Timezone: a.Timezone}
	mustNil(t, e.consoleStore(t).FinishAnnounce(ctx, a.ID, ev))

	var typ string
	var payload []byte
	if err := e.owner.QueryRow(ctx, `SELECT type, payload FROM tenancy.outbox WHERE clinic_id = $1`, a.ID).Scan(&typ, &payload); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	mustNil(t, json.Unmarshal(payload, &got))
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if typ != "clinic.created" || !slices.Equal(keys, []string{"clinic_id", "country", "kind", "slug", "timezone"}) || got["clinic_id"] != a.ID.String() {
		t.Errorf("type %q, payload %s", typ, payload)
	}
}

func TestTheConsoleRoleHasNoAccessToClinicalSchemas(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, table := range []string{"audit.entry", "identity.patient_session", "identity.otp_challenge", "identity.membership", "identity.staff_user"} {
		var n int
		refused(t, "console reading "+table, e.console.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n))
	}
}
