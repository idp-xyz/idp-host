package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"idp-host/adapters/store/postgres"
)

// D428: a database that lacks a migration although later ones ran is refused with the name of what is missing, before anything runs: neither the missing one nor one that is still to run.
func TestMigrateRefusesADatabaseThatLacksAnEarlierMigration(t *testing.T) {
	owner, service := scratchDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	count := func() (n int) {
		t.Helper()
		if err := conn.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refused := func(name string) {
		t.Helper()
		before := count()
		applied, err := postgres.Migrate(ctx, owner)
		if want := "migrations missing from the database although later ones ran: " + name + " (nothing was applied"; err == nil || len(applied) != 0 || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("applied %v, %v; want %q", applied, err, want)
		}
		if count() != before {
			t.Errorf("%d migrations are recorded, %d before", count(), before)
		}
	}
	all := count()
	if applied, err := postgres.Migrate(ctx, owner); err != nil || len(applied) != 0 {
		t.Fatalf("up to date: %v %v", applied, err)
	}

	// every migration ran, and one that is not the last is not recorded
	var name string
	if err := conn.QueryRow(ctx, `DELETE FROM schema_migrations WHERE version = $1 RETURNING name`, all-1).Scan(&name); err != nil {
		t.Fatal(err)
	}
	refused(name)
	exec(`INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, all-1, name)
	if applied, err := postgres.Migrate(ctx, owner); err != nil || len(applied) != 0 { // the lock was given back
		t.Fatalf("with its row back: %v %v", applied, err)
	}
	s, err := postgres.Open(ctx, service, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	// an empty database that says that the second ran: the first is missing, all the later ones are still to run, and no table is made
	exec(`DROP SCHEMA public CASCADE`)
	exec(`CREATE SCHEMA public`)
	exec(`CREATE TABLE schema_migrations (version int PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	exec(`INSERT INTO schema_migrations (version, name) VALUES (2, 'x')`)
	refused("0001_init.sql")
	var tables int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("%d tables: %v", tables, err)
	}
	exec(`DELETE FROM schema_migrations`)
	if applied, err := postgres.Migrate(ctx, owner); err != nil || len(applied) != all {
		t.Errorf("from the beginning: %d applied, %v", len(applied), err)
	}
}
