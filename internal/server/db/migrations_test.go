package db

import (
	"io/fs"
	"strings"
	"testing"
)

// Self-deploy runs the old server against the new schema until the switch:
// migrations only expand. Dropping, renaming or retyping needs a contract
// comment naming the release that stopped using what goes.
func TestMigrationsAreExpandOnly(t *testing.T) {
	if err := expandOnly("0099_bad.sql", "alter table services drop column stack;"); err == nil {
		t.Fatal("drop column without a contract comment passed")
	}
	if err := expandOnly("0099_bad.sql", "ALTER TABLE services RENAME COLUMN a TO b;"); err == nil {
		t.Fatal("rename passed")
	}
	if err := expandOnly("0099_bad.sql", "alter table services alter column port type bigint;"); err == nil {
		t.Fatal("type change passed")
	}
	// COLUMN is optional in Postgres.
	for _, bad := range []string{"alter table services drop stack;", "ALTER TABLE t ALTER port TYPE bigint;",
		"alter table t alter column port set data type bigint;", "drop table services;", "alter table t drop constraint c;"} {
		if err := expandOnly("0099_bad.sql", bad); err == nil {
			t.Errorf("%q passed", bad)
		}
	}
	// Relaxing is expanding.
	for _, ok := range []string{"alter table t alter column port drop not null;", "alter table t add column x int;",
		"alter type kind add value 'watch';"} {
		if err := expandOnly("0099_ok.sql", ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	if err := expandOnly("0099_ok.sql", "-- contract: v0.3.0\nalter table services drop column stack;"); err != nil {
		t.Fatalf("contract comment refused: %v", err)
	}
	if err := expandOnly("0099_ok.sql", "alter table services add column x int; -- dropping nothing"); err != nil {
		t.Fatalf("a comment mentioning drop refused: %v", err)
	}
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("migrations: %v %v", files, err)
	}
	for _, f := range files {
		b, err := fs.ReadFile(migrations, f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Compare(f, "migrations/0011") < 0 {
			continue // before self-deploy existed (and before any release)
		}
		if err := expandOnly(f, string(b)); err != nil {
			t.Error(err)
		}
	}
}
