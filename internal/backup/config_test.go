package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "backup.yaml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfig(t *testing.T) {
	p := writeConfig(t, `
target:
  repo: s3:https://s3.example.com/bucket/zyphron
  password_file: /etc/zyphron/restic.pw
  env:
    AWS_ACCESS_KEY_ID: abc
sources:
  postgres_container: zyphron-postgres
  db_name: zyphron
  db_user: zyphron
  paths: [/etc/zyphron]
`)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Target.Repo != "s3:https://s3.example.com/bucket/zyphron" || c.Target.Env["AWS_ACCESS_KEY_ID"] != "abc" ||
		c.Sources.DBName != "zyphron" || len(c.Sources.Paths) != 1 {
		t.Fatalf("config = %+v", c)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	cases := map[string]string{ //nolint:gosec // test inputs, no credentials
		"no repo":           "target: {password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u}",
		"no password file":  "target: {repo: /r}\nsources: {postgres_container: pg, db_name: d, db_user: u}",
		"no database":       "target: {repo: /r, password_file: /x}\nsources: {}",
		"relative path":     "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, paths: [etc]}",
		"unknown field":     "target: {repo: /r, password_file: /x, passwrd: y}\nsources: {postgres_container: pg, db_name: d, db_user: u}",
		"database no name":  "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, databases: [{container: c, db: d, user: u}]}",
		"database bad name": "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, databases: [{name: A_B, container: c, db: d, user: u}]}",
		"database no user":  "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, databases: [{name: shop, container: c, db: d}]}",
		"database twice":    "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, databases: [{name: shop, container: c, db: d, user: u}, {name: shop, container: c, db: e, user: u}]}",
	}
	for name, body := range cases {
		if _, err := LoadConfig(writeConfig(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: error leaks a secret: %v", name, err)
		}
	}
}
