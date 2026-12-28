package plan

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDefaultReleasePolicyMatchesSpec(t *testing.T) {
	p := DefaultReleasePolicy()
	if !slices.Equal(p.CanarySteps, []int{5, 25, 50, 100}) {
		t.Errorf("CanarySteps = %v", p.CanarySteps)
	}
	for name, got := range map[string]struct{ got, want time.Duration }{
		"StepHold":       {p.StepHold.D(), 2 * time.Minute},
		"BlueGreenHold":  {p.BlueGreenHold.D(), 15 * time.Minute},
		"Watch":          {p.Watch.D(), 10 * time.Minute},
		"LowTrafficWait": {p.LowTrafficWait.D(), 10 * time.Minute},
		"ReadyTimeout":   {p.ReadyTimeout.D(), 5 * time.Minute},
	} {
		if got.got != got.want {
			t.Errorf("%s = %s, want %s", name, got.got, got.want)
		}
	}
	if p.MinRequests != 100 || p.MinSamples != 50 || p.ReadyPasses != 3 {
		t.Errorf("counts = %d/%d/%d", p.MinRequests, p.MinSamples, p.ReadyPasses)
	}
	if p.MaxErrorRate != 0.01 || p.ErrorRateFactor != 2 || p.P95Factor != 1.5 || p.P95SlackMS != 100 {
		t.Errorf("thresholds = %v %v %v %v", p.MaxErrorRate, p.ErrorRateFactor, p.P95Factor, p.P95SlackMS)
	}
	if p.KeepReleases != 5 {
		t.Errorf("KeepReleases = %d", p.KeepReleases)
	}
}

func version(id, image string) *Version {
	return &Version{ReleaseID: id, Container: Container{Image: image}}
}

func svcPlan() Plan {
	pol := DefaultReleasePolicy()
	return Plan{
		Services: []Service{{Project: "demo", Name: "web", Port: 8080, Strategy: StrategyCanary,
			Stable: version("r1", "web:1"), Candidate: version("r2", "web:2"), Release: &pol}},
		Routes: []Route{{Hosts: []string{"demo.zyphron.example"}, Upstreams: []Upstream{{Service: "demo-web", Port: 8080, Weight: 1}}}},
	}
}

func TestValidateServices(t *testing.T) {
	if err := svcPlan().Validate(); err != nil {
		t.Fatalf("valid service plan rejected: %v", err)
	}
	withCron := svcPlan()
	withCron.Services[0].Cron = []CronJob{{Name: "cleanup", Schedule: "*/5 * * * *", Command: []string{"app", "cleanup"}},
		{Name: "report", Schedule: "0 9 * * mon", Command: []string{"app", "report"}, Timezone: "Asia/Kolkata", TimeoutSec: 600}}
	if err := withCron.Validate(); err != nil {
		t.Fatalf("valid cron rejected: %v", err)
	}
	cases := map[string]func(p *Plan){
		"duplicate id": func(p *Plan) { p.Services = append(p.Services, p.Services[0]) },
		"id clashes with a container": func(p *Plan) {
			p.Containers = []Container{{Service: "demo-web", Name: "x", Image: "x:1"}}
		},
		"project required":    func(p *Plan) { p.Services[0].Project = "" },
		"bad name charset":    func(p *Plan) { p.Services[0].Name = "Web_1" },
		"port 0":              func(p *Plan) { p.Services[0].Port = 0 },
		"port too big":        func(p *Plan) { p.Services[0].Port = 70000 },
		"negative replicas":   func(p *Plan) { p.Services[0].Replicas = -1 },
		"unknown strategy":    func(p *Plan) { p.Services[0].Strategy = "yolo" },
		"recreate with route": func(p *Plan) { p.Services[0].Strategy = StrategyRecreate },
		"steps not increasing": func(p *Plan) {
			p.Services[0].Release.CanarySteps = []int{5, 50, 25, 100}
		},
		"steps not ending at 100": func(p *Plan) { p.Services[0].Release.CanarySteps = []int{5, 25, 50} },
		"step zero":               func(p *Plan) { p.Services[0].Release.CanarySteps = []int{0, 100} },
		"candidate without policy": func(p *Plan) {
			p.Services[0].Release = nil
		},
		"candidate image required": func(p *Plan) { p.Services[0].Candidate.Container.Image = "" },
		"stable image required":    func(p *Plan) { p.Services[0].Stable.Container.Image = "" },
		"release id required":      func(p *Plan) { p.Services[0].Candidate.ReleaseID = "" },
		"release id charset":       func(p *Plan) { p.Services[0].Candidate.ReleaseID = "R 2" },
		"same release twice":       func(p *Plan) { p.Services[0].Candidate.ReleaseID = "r1" },
		"unknown action":           func(p *Plan) { p.Services[0].Action = "explode" },
		"version mount at /": func(p *Plan) {
			p.Services[0].Candidate.Container.Volumes = []Mount{{Source: "data", Target: "/"}}
		},
		"cron bad schedule": func(p *Plan) { p.Services[0].Cron = []CronJob{{Name: "x", Schedule: "* *", Command: []string{"a"}}} },
		"cron no command":   func(p *Plan) { p.Services[0].Cron = []CronJob{{Name: "x", Schedule: "@daily"}} },
		"cron bad name": func(p *Plan) {
			p.Services[0].Cron = []CronJob{{Name: "X Y", Schedule: "@daily", Command: []string{"a"}}}
		},
		"cron bad timezone": func(p *Plan) {
			p.Services[0].Cron = []CronJob{{Name: "x", Schedule: "@daily", Command: []string{"a"}, Timezone: "Mars/Olympus"}}
		},
		"cron twice": func(p *Plan) {
			p.Services[0].Cron = []CronJob{{Name: "x", Schedule: "@daily", Command: []string{"a"}}, {Name: "x", Schedule: "@hourly", Command: []string{"b"}}}
		},
		"cron negative timeout": func(p *Plan) {
			p.Services[0].Cron = []CronJob{{Name: "x", Schedule: "@daily", Command: []string{"a"}, TimeoutSec: -1}}
		},
		"version bad network": func(p *Plan) {
			p.Services[0].Candidate.Container.Networks = []string{"bad net"}
		},
		"version mount relative source": func(p *Plan) {
			p.Services[0].Stable.Container.Volumes = []Mount{{Source: "../etc", Target: "/data"}}
		},
		"negative factor": func(p *Plan) { p.Services[0].Release.P95Factor = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := svcPlan()
			pol := *p.Services[0].Release
			pol.CanarySteps = slices.Clone(pol.CanarySteps)
			p.Services[0].Release = &pol
			mutate(&p)
			if err := p.Validate(); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestRecreateAllowedWithoutRoute(t *testing.T) {
	p := svcPlan()
	p.Routes = nil
	p.Services[0].Strategy = StrategyRecreate
	if err := p.Validate(); err != nil {
		t.Fatalf("recreate for an unrouted service rejected: %v", err)
	}
}

func TestEffectiveStrategy(t *testing.T) {
	if s := (Service{}).EffectiveStrategy(); s != StrategyBlueGreen {
		t.Errorf("1 replica default = %s", s)
	}
	if s := (Service{Replicas: 3}).EffectiveStrategy(); s != StrategyRolling {
		t.Errorf("3 replicas default = %s", s)
	}
	if s := (Service{Strategy: StrategyCanary}).EffectiveStrategy(); s != StrategyCanary {
		t.Errorf("explicit = %s", s)
	}
}

func TestRouteMayReferenceService(t *testing.T) {
	p := svcPlan()
	p.Routes[0].Upstreams[0].Service = "demo-api"
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "demo-api") {
		t.Fatalf("unknown upstream accepted or unnamed: %v", err)
	}
	p = svcPlan()
	if got := p.Services[0].ID(); got != "demo-web" {
		t.Fatalf("ID = %s", got)
	}
}

func TestDurationJSONRoundTrip(t *testing.T) {
	pol := DefaultReleasePolicy()
	pol.StepHold = Duration(1500 * time.Millisecond)
	b, err := json.Marshal(pol)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"step_hold":"1.5s"`) {
		t.Fatalf("durations are not strings: %s", b)
	}
	var back ReleasePolicy
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.StepHold.D() != 1500*time.Millisecond || back.Watch.D() != 10*time.Minute {
		t.Fatalf("round trip lost values: %+v", back)
	}
	for _, bad := range []string{`"soon"`, `5`, `"-1s"`} {
		var d Duration
		if err := json.Unmarshal([]byte(bad), &d); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// Adding services must not change how existing containers hash.
func TestServicesDoNotChangeContainerHashes(t *testing.T) {
	TestSpecHashFormatIsStable(t)
}

func TestWorkerServiceNeedsNoPort(t *testing.T) {
	w := Service{Project: "demo", Name: "worker", Stable: &Version{ReleaseID: "r1", Container: Container{Image: "w:1"}}}
	if err := validateService(w, false); err != nil {
		t.Fatalf("unrouted worker without a port refused: %v", err)
	}
	if err := validateService(w, true); err == nil {
		t.Fatal("routed service without a port accepted")
	}
}
