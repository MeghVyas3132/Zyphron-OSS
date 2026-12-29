package api

import (
	"net/http"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// A list the owner sends replaces the old one: nothing an entry leaves out
// comes from the entry that was in its place.
func TestListsAreReplacedAsAWhole(t *testing.T) {
	web := running("web", 8080)
	web.Cron = []plan.CronJob{{Name: "report", Schedule: "0 1 * * *", Command: []string{"a", "b"}, Timezone: "Asia/Kolkata", TimeoutSec: 60},
		{Name: "backup", Schedule: "0 2 * * *", Command: []string{"b"}}}
	web.Volumes = []plan.Mount{{Source: "conf", Target: "/conf", ReadOnly: true}, {Source: "data", Target: "/data"}}
	e := newMemEnv(t, compile.Project{Name: "shop", Services: []compile.Service{web}})

	e.call("PUT", "/v1/projects/shop/services/web", `{"cron":[{"name":"backup","schedule":"0 2 * * *","command":["b"]}],
		"volumes":[{"source":"data","target":"/data"},{"source":"conf","target":"/conf"}]}`, http.StatusOK)
	got := e.service("shop", "web")
	if len(got.Cron) != 1 || got.Cron[0].Timezone != "" || got.Cron[0].TimeoutSec != 0 {
		t.Errorf("cron %+v", got.Cron)
	}
	if len(got.Volumes) != 2 || got.Volumes[0].ReadOnly || got.Volumes[1].ReadOnly {
		t.Errorf("volumes %+v", got.Volumes)
	}
	// What is not named stays.
	e.call("PUT", "/v1/projects/shop/services/web", `{"replicas":1}`, http.StatusOK)
	if got := e.service("shop", "web"); len(got.Cron) != 1 || len(got.Volumes) != 2 {
		t.Errorf("a field left out changed: %+v", got)
	}
}
