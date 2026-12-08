//go:build integration

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func findByID(obs []Observed, id string) (Observed, bool) {
	for _, o := range obs {
		if o.ID == id {
			return o, true
		}
	}
	return Observed{}, false
}

func TestDockerLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	rt, err := NewDocker()
	if err != nil {
		t.Fatalf("docker: %v", err)
	}
	const network = "zyphron-it"
	if err := rt.EnsureNetwork(ctx, network); err != nil {
		t.Fatalf("ensure network: %v", err)
	}
	if err := rt.EnsureNetwork(ctx, network); err != nil { // idempotent
		t.Fatalf("ensure network twice: %v", err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), network) })

	const image = "traefik/whoami:v1.10"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatalf("pull: %v", err)
	}
	c := plan.Container{
		Service: "it", Name: "zyphron-it-" + time.Now().Format("150405"), Image: image,
		Networks: []string{network}, MemoryMB: 64, Restart: "unless-stopped",
		Env: map[string]string{"WHOAMI_NAME": "it"},
	}
	labels := map[string]string{"art.zyphron.managed": "true", "art.zyphron.service": "it"}
	id, err := rt.Create(ctx, c, labels)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })

	if err := rt.Start(ctx, id); err != nil {
		t.Fatalf("start: %v", err)
	}
	obs, err := rt.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	o, ok := findByID(obs, id)
	if !ok || !o.Running || o.Labels["art.zyphron.service"] != "it" || o.Image != image {
		t.Fatalf("after start: found=%v observed=%+v", ok, o)
	}
	healthy, err := rt.Healthy(ctx, id)
	if err != nil || !healthy {
		t.Fatalf("healthy (no healthcheck means running): %v %v", healthy, err)
	}
	if err := rt.Stop(ctx, id, 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if err := rt.Remove(ctx, id); err != nil {
		t.Fatalf("remove: %v", err)
	}
	obs, _ = rt.List(ctx)
	if _, ok := findByID(obs, id); ok {
		t.Fatal("container still listed after remove")
	}
}

// Version containers are reachable only by their own name; plain containers by
// their service name.
func TestDockerAliases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const network = "zyphron-it-alias"
	if err := rt.EnsureNetwork(ctx, network); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), network) })
	const image = "traefik/whoami:v1.10"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405.000")[7:]
	for _, tc := range []struct {
		c    plan.Container
		want string
		not  string
	}{
		{plan.Container{Service: "demo-web", Name: "demo-web-r1-1-" + suffix, Aliases: []string{"demo-web-r1-1-" + suffix}}, "demo-web-r1-1-" + suffix, "demo-web"},
		{plan.Container{Service: "plain", Name: "plain-x-" + suffix}, "plain", ""},
	} {
		tc.c.Image, tc.c.Networks = image, []string{network}
		id, err := rt.Create(ctx, tc.c, map[string]string{"art.zyphron.managed": "true"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
		res, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		aliases := res.Container.NetworkSettings.Networks[network].Aliases
		if !slices.Contains(aliases, tc.want) || (tc.not != "" && slices.Contains(aliases, tc.not)) {
			t.Fatalf("%s: aliases %v, want %q and not %q", tc.c.Name, aliases, tc.want, tc.not)
		}
	}
}

// Removing a container must not leave its image's anonymous volumes behind:
// each replaced version of an app whose image declares VOLUME would
// otherwise keep a volume, until the disk fills up.
func TestRemoveDeletesAnonymousVolumes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const img = "postgres:17-alpine" // declares VOLUME /var/lib/postgresql/data
	if err := rt.Pull(ctx, img); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, plan.Container{Service: "vol", Name: "zy-it-anonvol", Image: img}, map[string]string{"art.zyphron.test": "vol"})
	if err != nil {
		t.Fatal(err)
	}
	insp, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var vol string
	for _, m := range insp.Container.Mounts {
		if m.Type == "volume" {
			vol = m.Name
		}
	}
	if vol == "" {
		t.Fatal("the container has no anonymous volume to test with")
	}
	if err := rt.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.cli.VolumeInspect(ctx, vol, client.VolumeInspectOptions{}); err == nil {
		_, _ = rt.cli.VolumeRemove(context.Background(), vol, client.VolumeRemoveOptions{})
		t.Fatalf("volume %s was left behind", vol)
	}
}

// A scoped runtime lists only its own containers, and an unscoped one only
// unscoped containers: tests that run agents on a shared Docker do not
// remove each other's containers.
func TestScopeSeparatesContainers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	plain, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	scoped.Scope = "it-" + time.Now().Format("150405.000")
	const image = "alpine:3.22"
	if err := plain.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{LabelManaged: "true", LabelService: "scope-it"}
	mk := func(rt *Docker, name string) string {
		id, err := rt.Create(ctx, plan.Container{Service: "scope-it", Name: name, Image: image, Command: []string{"sleep", "30"}}, labels)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = plain.Remove(context.Background(), id) })
		return id
	}
	suffix := time.Now().Format("150405")
	inScope, outside := mk(scoped, "zyphron-scope-in-"+suffix), mk(plain, "zyphron-scope-out-"+suffix)
	has := func(rt *Docker, id string) bool {
		obs, err := rt.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range obs {
			if o.ID == id {
				return true
			}
		}
		return false
	}
	if !has(scoped, inScope) || has(scoped, outside) || has(plain, inScope) || !has(plain, outside) {
		t.Fatalf("scoped sees in %v out %v; plain sees in %v out %v",
			has(scoped, inScope), has(scoped, outside), has(plain, inScope), has(plain, outside))
	}
	if labels[LabelScope] != "" {
		t.Fatal("Create changed the caller's labels")
	}
}

// A system component's env file reaches the container's environment.
func TestDockerEnvFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const image = "alpine:3.22"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "x.env")
	if err := os.WriteFile(f, []byte("TOKEN=s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := plan.Container{Service: "envfile", Name: "envfile-" + time.Now().Format("150405.000")[7:], Image: image, System: true,
		Env: map[string]string{"A": "1"}, EnvFile: f}
	id, err := rt.Create(ctx, c, map[string]string{"art.zyphron.managed": "true"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	res, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if env := res.Container.Config.Env; !slices.Contains(env, "TOKEN=s3cret") || !slices.Contains(env, "A=1") {
		t.Fatalf("env %v", env)
	}
}
