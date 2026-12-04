package plan

import (
	"errors"
	"path"
)

// Job is a one-off container the server asks the agent to run, such as a
// pipeline's test step. The agent copies SourceDir (a checkout on the host) to
// a scratch directory, mounts the copy read-write at Workdir and removes both
// container and copy afterwards.
type Job struct {
	ID         string            `json:"id"`
	Image      string            `json:"image"`
	Cmd        []string          `json:"cmd"`
	Workdir    string            `json:"workdir,omitempty"`    // default /src
	SourceDir  string            `json:"source_dir,omitempty"` // empty: no checkout
	Env        map[string]string `json:"env,omitempty"`
	CPUs       float64           `json:"cpus,omitempty"`      // default 1
	MemoryMB   int               `json:"memory_mb,omitempty"` // default 2048
	TimeoutSec int               `json:"timeout,omitempty"`   // default 1800
}

// ErrNoJob means no job has that id, or it is no longer running.
var ErrNoJob = errors.New("no such job")

// JobResult is how a job ended. ExitCode is -1 when the container never
// finished (timeout, cancel, error).
type JobResult struct {
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

// Validate checks a job before it is queued or run.
func (j Job) Validate() error {
	switch {
	case j.Image == "":
		return errors.New("job: image is required")
	case len(j.Cmd) == 0:
		return errors.New("job: cmd is required")
	case j.Workdir != "" && !path.IsAbs(j.Workdir):
		return errors.New("job: workdir must be an absolute path")
	case j.SourceDir != "" && !path.IsAbs(j.SourceDir):
		return errors.New("job: source_dir must be an absolute path")
	case j.CPUs < 0 || j.MemoryMB < 0 || j.TimeoutSec < 0:
		return errors.New("job: limits must not be negative")
	}
	return nil
}
