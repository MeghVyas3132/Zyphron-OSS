//go:build integration

package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func dockerWorker(t *testing.T, url, root string) *runtime.Docker {
	t.Helper()
	d, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	startWorker(t, url, &recordingRunnerOrReal{rt: d, runner: d}, root)
	return d
}

// noJobContainer fails if a container of job id is left.
func noJobContainer(t *testing.T, d *runtime.Docker, id string) {
	t.Helper()
	obs, err := d.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range obs {
		if o.Labels[LabelTestJob] == id {
			t.Fatalf("job %s left container %s (running %v)", id, o.Name, o.Running)
		}
	}
}

func TestJobHasNoDockerSocket(t *testing.T) {
	root := t.TempDir()
	src := checkout(t, root)
	srv, url := newJobServer(t, plan.Job{ID: "jsock", Image: "alpine:3.22", SourceDir: src,
		Cmd: []string{"sh", "-c", "test ! -e /var/run/docker.sock && test ! -e /run/docker.sock && echo no-socket && cat hello.txt && touch made-here"}})
	d := dockerWorker(t, url, root)
	o := srv.wait(t, 3*time.Minute)
	if o.res.ExitCode != 0 || o.res.Error != "" {
		t.Fatalf("result %+v\n%s", o.res, srv.log("jsock"))
	}
	if l := srv.log("jsock"); !strings.Contains(l, "no-socket") || !strings.Contains(l, "from the checkout") {
		t.Fatalf("logs %q", l)
	}
	noJobContainer(t, d, "jsock")
}

func TestJobTimeoutKillsContainer(t *testing.T) {
	srv, url := newJobServer(t, plan.Job{ID: "jslow", Image: "alpine:3.22", Cmd: []string{"sleep", "300"}, TimeoutSec: 3})
	d := dockerWorker(t, url, t.TempDir())
	start := time.Now()
	o := srv.wait(t, 3*time.Minute)
	if o.res.ExitCode != -1 || !strings.Contains(o.res.Error, "timed out after 3s") {
		t.Fatalf("result %+v", o.res)
	}
	if d := time.Since(start); d > 90*time.Second {
		t.Fatalf("a 3s timeout took %s", d)
	}
	if !strings.Contains(srv.log("jslow"), "timed out") {
		t.Fatalf("logs %q", srv.log("jslow"))
	}
	noJobContainer(t, d, "jslow")
}

func TestCancelledJobStops(t *testing.T) {
	srv, url := newJobServer(t, plan.Job{ID: "jcancel", Image: "alpine:3.22", Cmd: []string{"sh", "-c", "echo started; sleep 300"}})
	srv.cancelWhen = "started"
	d := dockerWorker(t, url, t.TempDir())
	o := srv.wait(t, 3*time.Minute)
	if o.res.ExitCode != -1 || o.res.Error != "cancelled" {
		t.Fatalf("result %+v\n%s", o.res, srv.log("jcancel"))
	}
	noJobContainer(t, d, "jcancel")
}

// A project's tests cannot fork-bomb the host: test jobs have a PIDs limit,
// and no swap beyond their memory limit.
func TestJobLimits(t *testing.T) {
	srv, url := newJobServer(t, plan.Job{ID: "jlimits", Image: "alpine:3.22", MemoryMB: 64,
		Cmd: []string{"sh", "-c", "echo pids=$(cat /sys/fs/cgroup/pids.max) swap=$(cat /sys/fs/cgroup/memory.swap.max 2>/dev/null || echo none)"}})
	dockerWorker(t, url, t.TempDir())
	o := srv.wait(t, 3*time.Minute)
	l := srv.log("jlimits")
	if o.res.ExitCode != 0 || !strings.Contains(l, "pids=1024") {
		t.Fatalf("result %+v\n%s", o.res, l)
	}
	if strings.Contains(l, "swap=") && !strings.Contains(l, "swap=0") && !strings.Contains(l, "swap=none") {
		t.Fatalf("swap beyond the memory limit: %s", l)
	}
}
