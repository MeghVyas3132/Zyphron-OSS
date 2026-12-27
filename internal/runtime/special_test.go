package runtime

import (
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestSpecial(t *testing.T) {
	// What Docker reports for a plain Compose container is nothing special.
	if s, hard := special(&container.HostConfig{IpcMode: "private", NetworkMode: "shop_default", ShmSize: 64 << 20,
		SecurityOpt: []string{"no-new-privileges:true"}}); len(s) != 0 || !hard {
		t.Fatalf("%v %v", s, hard)
	}
	s, hard := special(&container.HostConfig{Privileged: true, PidMode: "host", ExtraHosts: []string{"a.example.com:host-gateway"}, SecurityOpt: []string{"label=disable"}})
	if hard || !slices.Equal(s, []string{"privileged", "pid host", "extra_hosts a.example.com:host-gateway", "security_opt label=disable"}) {
		t.Fatalf("%q", s)
	}
}
