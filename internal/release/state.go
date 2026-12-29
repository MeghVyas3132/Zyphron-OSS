package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Phases of a release.
const (
	PhaseStarting   = "starting"    // candidate containers start and pass readiness
	PhaseReady      = "ready"       // ready; the release command runs here
	PhaseReleasing  = "releasing"   // traffic shifts step by step
	PhaseWatching   = "watching"    // at 100 %, post-release watch
	PhasePromoted   = "promoted"    // done
	PhaseRolledBack = "rolled-back" // analysis breach: back on stable
	PhaseAborted    = "aborted"     // the owner aborted: back on stable
	PhaseFailed     = "failed"      // never ready, or the release command failed
	PhasePaused     = "paused"
)

func terminal(phase string) bool {
	return phase == PhasePromoted || phase == PhaseRolledBack || phase == PhaseAborted || phase == PhaseFailed
}

// Release command states.
const (
	cmdRunning = "running"
	cmdDone    = "done"
)

// State is everything the machine needs to resume a service's release after an
// agent restart. One file per service.
type State struct {
	Service   string    `json:"service"`
	Stable    string    `json:"stable,omitempty"`    // release id serving before this release
	Previous  string    `json:"previous,omitempty"`  // the stable before the last promotion, kept for rollback
	WarmUntil time.Time `json:"warm_until,omitzero"` // Previous keeps running until then (blue-green hold)
	// Failed is the last release that did not make it: stopped once the drain
	// after SwitchedBack has passed, and kept until the next release for its logs.
	Failed string `json:"failed,omitempty"`
	// SwitchedBack is when a rollback moved all traffic back to Stable; the
	// candidate is stopped only once the drain after it has passed.
	SwitchedBack time.Time      `json:"switched_back,omitzero"`
	Release      string         `json:"release,omitempty"`   // candidate release id
	Phase        string         `json:"phase,omitempty"`     // see Phase*
	PausedOf     string         `json:"paused_of,omitempty"` // phase to resume
	Step         int            `json:"step"`                // canary step index
	Rolled       int            `json:"rolled"`              // rolling: candidate replicas taking traffic
	RollStop     bool           `json:"roll_stop,omitempty"` // rolling: stop stable replica Rolled after the drain
	Recreated    bool           `json:"recreated,omitempty"` // recreate: old version stopped
	Weights      map[string]int `json:"weights,omitempty"`
	ReadyPasses  int            `json:"ready_passes,omitempty"`
	Cmd          string         `json:"cmd,omitempty"` // release command: "", running, done
	CmdSince     time.Time      `json:"cmd_since,omitzero"`
	TrimAt       time.Time      `json:"trim_at,omitzero"` // extra replicas are removed from here on
	// KeeperPolled: the agent's long-poll got through the new server (self-deploy).
	KeeperPolled bool      `json:"keeper_polled,omitempty"`
	KeeperSince  time.Time `json:"keeper_since,omitzero"` // the new server's time to get ready starts here
	Started      time.Time `json:"started,omitzero"`
	PhaseSince   time.Time `json:"phase_since,omitzero"`
	StepSince    time.Time `json:"step_since,omitzero"`
	StableDown   bool      `json:"stable_down,omitempty"`
	TestFails    int       `json:"test_fails,omitempty"`       // passes in a row whose test requests only the candidate failed
	DownPasses   int       `json:"down_passes,omitempty"`      // passes in a row that found no copy of the candidate healthy
	Pending      string    `json:"pending_rollback,omitempty"` // breach seen while stable was down
	Seq          int       `json:"seq"`
	ActionRev    int64     `json:"action_revision,omitempty"`
	// Policy and Strategy are pinned when a release begins: a service change
	// while it runs applies to the next release.
	Policy *plan.ReleasePolicy `json:"policy,omitempty"`
	// PromoteWanted: the owner asked to promote; done once every candidate
	// replica is ready.
	PromoteWanted bool `json:"promote_wanted,omitempty"`
	// Spec is the candidate's version and StableSpec the version it releases
	// over, pinned when the release begins: after the agent promotes, Spec is what
	// serves even if the server never heard (a later plan may still name the old
	// stable).
	Spec       *plan.Version `json:"spec,omitempty"`
	StableSpec *plan.Version `json:"stable_spec,omitempty"`
	Strategy   string        `json:"strategy,omitempty"`
	// Leaving are releases this one replaced while they still ran, traffic
	// included. They go once LeaveAt, the drain after the last of it, has passed.
	Leaving []string  `json:"leaving,omitempty"`
	LeaveAt time.Time `json:"leave_at,omitzero"`
}

func statePath(dir, service string) string { return filepath.Join(dir, service+".json") }

func loadState(dir, service string) (*State, error) {
	b, err := os.ReadFile(statePath(dir, service))
	if errors.Is(err, fs.ErrNotExist) {
		return &State{Service: service}, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		// A damaged disk. Without a state the service would have no routes at
		// all; with a fresh one the plan's stable version serves. The file is
		// kept to look at. Seq goes far past the old one: the server drops
		// events whose ids it has seen.
		path := statePath(dir, service)
		if rerr := os.Rename(path, path+".unreadable"); rerr != nil {
			return nil, fmt.Errorf("release state %s: %w", service, errors.Join(err, rerr))
		}
		return &State{Service: service, Seq: int(time.Now().Unix())}, nil
	}
	return &st, nil
}

// saveState writes atomically: temp file, fsync, rename, fsync the directory.
func saveState(dir string, st *State) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, st.Service+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, statePath(dir, st.Service)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// Forget deletes the state of services that are not in keep (they were
// deleted): one created later under the same name starts afresh.
func (m *Machine) Forget(keep map[string]bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, err := os.ReadDir(m.StateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || keep[id] {
			continue
		}
		m.stopJobs(id, "")
		delete(m.states, id)
		delete(m.unsent, id)
		if err := os.Remove(filepath.Join(m.StateDir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Weights returns the route weights service id had when its state was last
// saved (nothing if it has none), so a restarted agent routes as before its
// first release tick.
func (m *Machine) Weights(id string) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.states[id]; ok {
		return maps.Clone(st.Weights), nil
	}
	st, err := loadState(m.StateDir, id)
	if err != nil {
		return nil, err
	}
	return maps.Clone(st.Weights), nil
}
