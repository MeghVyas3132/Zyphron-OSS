package plan

import (
	"strings"
	"testing"
)

func TestJobValidate(t *testing.T) {
	ok := Job{Image: "node:24.11-alpine3.22", Cmd: []string{"npm", "test"}, Workdir: "/src", SourceDir: "/var/lib/zyphron/sources/x"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid job refused: %v", err)
	}
	for name, tc := range map[string]struct {
		mut  func(*Job)
		want string
	}{
		"no image":        {func(j *Job) { j.Image = "" }, "image"},
		"no command":      {func(j *Job) { j.Cmd = nil }, "cmd"},
		"relative work":   {func(j *Job) { j.Workdir = "src" }, "workdir"},
		"relative source": {func(j *Job) { j.SourceDir = "x" }, "source_dir"},
		"negative limits": {func(j *Job) { j.MemoryMB = -1 }, "negative"},
		"negative time":   {func(j *Job) { j.TimeoutSec = -1 }, "negative"},
	} {
		j := ok
		tc.mut(&j)
		if err := j.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
