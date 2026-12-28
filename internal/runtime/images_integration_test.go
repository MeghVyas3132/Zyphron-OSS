//go:build integration

package runtime

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestImages(t *testing.T) {
	d, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	docker := func(stdin string, args ...string) string {
		t.Helper()
		c := exec.Command("docker", args...)
		c.Stdin = strings.NewReader(stdin)
		out, err := c.Output()
		if err != nil {
			t.Fatalf("docker %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	const used, free = "zyphron-it-images:used", "zyphron-it-images:free"
	docker("FROM scratch\nLABEL a=used\nCMD [\"/x\"]\n", "build", "-q", "-t", used, "-")
	docker("FROM scratch\nLABEL a=free\nCMD [\"/x\"]\n", "build", "-q", "-t", free, "-")
	id := docker("", "create", used)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", id).Run()
		_ = exec.Command("docker", "rmi", "-f", used, free).Run()
	})
	find := func(name string) (LocalImage, bool) {
		t.Helper()
		list, err := d.Images(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(list, func(i LocalImage) bool { return slices.Contains(i.Names, name) })
		if i < 0 {
			return LocalImage{}, false
		}
		return list[i], true
	}
	// A stopped container uses its image too.
	if i, ok := find(used); !ok || !i.Used || !strings.HasPrefix(i.ID, "sha256:") || i.Created.IsZero() {
		t.Fatalf("%+v %v", i, ok)
	}
	i, ok := find(free)
	if !ok || i.Used {
		t.Fatalf("%+v %v", i, ok)
	}
	for _, ref := range i.Names {
		if _, err := d.RemoveImage(t.Context(), ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := find(free); ok {
		t.Fatal("still there")
	}
	if _, err := d.RemoveImage(t.Context(), used); err == nil {
		t.Fatal("removed an image a container uses")
	}
}
