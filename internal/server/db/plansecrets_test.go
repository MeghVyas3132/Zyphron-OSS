package db

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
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

func secretPlan() plan.Plan {
	version := func(id string) *plan.Version {
		return &plan.Version{ReleaseID: id, Container: plan.Container{Image: "shop:1", Env: map[string]string{"STRIPE_KEY": "s3cret-" + id}}}
	}
	policy := plan.DefaultReleasePolicy()
	return plan.Plan{
		Containers: []plan.Container{{Service: "old", Name: "old", Image: "old:1", Env: map[string]string{"MODE": "live"}}},
		Services: []plan.Service{{Project: "shop", Name: "web", Stable: version("r1"), Candidate: version("r2"), Release: &policy},
			{Project: "shop", Name: "plain", Stable: &plan.Version{ReleaseID: "r3", Container: plan.Container{Image: "plain:1"}}}},
		Adopted: []plan.Adopted{{Name: "legacy-db-1", Project: "shop", Spec: &plan.AdoptedSpec{ImageID: "sha256:pg", Env: []string{"POSTGRES_INITDB_ARGS=s3cret-db"}}}},
	}
}

// A stored plan, and so a dump of the database, holds no app's secrets in the clear.
func TestStoredPlanIsSealed(t *testing.T) {
	d := &DB{box: box(t)}
	p := secretPlan()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(p)
	body, sealed, err := d.encodePlan(p, true)
	if err != nil || len(sealed) == 0 {
		t.Fatalf("sealed %d bytes, %v", len(sealed), err)
	}
	if bytes.Contains(body, []byte("s3cret")) || bytes.Contains(sealed, []byte("s3cret")) {
		t.Fatalf("in the clear: %s", body)
	}
	if now, _ := json.Marshal(p); !bytes.Equal(now, want) {
		t.Fatal("storing a plan changed the caller's")
	}
	got, err := d.decodePlan(body, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if is, _ := json.Marshal(got); !bytes.Equal(is, want) {
		t.Fatalf("read back %s\nwant %s", is, want)
	}
	// A plan from before is read as it is; without the key a sealed one is not.
	if got, err := d.decodePlan(want, nil); err != nil || got.Services[0].Stable.Container.Env["STRIPE_KEY"] != "s3cret-r1" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := (&DB{}).decodePlan(body, sealed); err == nil {
		t.Fatal("a sealed plan was read without the master key, and its environment dropped")
	}
	// While the server itself is released, as its previous version reads it.
	if body, sealed, err := d.encodePlan(p, false); err != nil || sealed != nil || !bytes.Equal(body, want) {
		t.Fatalf("%s %v", body, err)
	}
}
