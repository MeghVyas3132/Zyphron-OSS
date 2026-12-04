//go:build integration

package db

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func box(t *testing.T) *secret.Box {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	if _, err := secret.Generate(p); err != nil {
		t.Fatal(err)
	}
	b, err := secret.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Service env (app secrets) is sealed at rest: neither the env column nor a
// backup of the database holds it in the clear.
func TestServiceEnvSealedAtRest(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	// Written before the server had a master key: plain.
	if err := d.PutService(ctx, "shop", compile.Service{Name: "old", Env: map[string]string{"TOKEN": "plain-old-value"}}); err != nil {
		t.Fatal(err)
	}
	d.UseSealer(box(t))
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Env: map[string]string{"TOKEN": "sup3r-s3cret"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := d.SealPlainEnv(ctx); err != nil || n != 1 {
		t.Fatalf("sealed %d plain rows, %v", n, err)
	}
	rows, err := d.pool.Query(ctx, `select name, env::text, coalesce(env_sealed, '') from services`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, env string
		var sealed []byte
		if err := rows.Scan(&name, &env, &sealed); err != nil {
			t.Fatal(err)
		}
		if env != "{}" || len(sealed) == 0 || bytes.Contains(sealed, []byte("s3cr3t")) || bytes.Contains(sealed, []byte("plain-old")) {
			t.Fatalf("%s at rest: env %s, sealed %q", name, env, sealed)
		}
	}
	rows.Close()
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range snap.Projects[0].Services {
		got[s.Name] = s.Env["TOKEN"]
	}
	if got["web"] != "sup3r-s3cret" || got["old"] != "plain-old-value" {
		t.Fatalf("env read back %v", got)
	}
	// Without the key the server refuses to guess.
	d.UseSealer(nil)
	if _, err := d.Snapshot(ctx); err == nil {
		t.Fatal("sealed env read without the master key")
	}
}
