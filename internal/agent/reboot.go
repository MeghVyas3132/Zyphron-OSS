package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Event kinds of a restart of the server that the owner planned.
const (
	KindRebooted     = "reboot.done"
	KindRebootFailed = "reboot.failed" // it did not restart, or something did not come back
)

const (
	rebootPatience = 2 * time.Hour    // how long it waits for a release or backup to end
	rebootStuck    = 5 * time.Minute  // the machine should be gone long before
	rebootSettle   = 45 * time.Second // Docker starts containers itself first
	rebootGiveUp   = 5 * time.Minute  // after the agent is back
)

// Rebooter restarts the machine when the owner said so, never by itself. It
// remembers what ran and sees to it that all of it runs again.
type Rebooter struct {
	RT        runtime.Runtime
	StatePath string
	Needed    func() bool                        // an update waits for a restart
	Serves    func(service, release string) bool // whether that version is the live one
	Busy      func() string                      // what must not be cut off, in words ("" for nothing)
	Now       func() time.Time
	BootID    func() string
	Reboot    func(ctx context.Context) error
	Log       *slog.Logger

	mu     sync.Mutex
	loaded bool
	st     rebootState
	back   time.Time // when this agent found the machine restarted
}

type rebootState struct {
	At      time.Time `json:"at"`   // when it is planned; zero: not
	Left    time.Time `json:"left"` // when the machine was told to restart
	Boot    string    `json:"boot"` // the boot it was told in
	Running []string  `json:"running"`
}

// SystemReboot asks systemd, which stops everything in order.
func SystemReboot(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "reboot").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl reboot: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// BootID is new with every start of the machine.
func BootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

func (r *Rebooter) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.BootID == nil {
		r.BootID = BootID
	}
	if r.Reboot == nil {
		r.Reboot = SystemReboot
	}
	if r.Log == nil {
		r.Log = slog.New(slog.DiscardHandler)
	}
	if err := loadJSON(r.StatePath, &r.st); err != nil {
		r.Log.Error("planned restart unreadable; forgetting it", "err", err)
		r.st = rebootState{}
	}
}

func (r *Rebooter) save(st rebootState) error {
	if err := saveJSON(r.StatePath, st); err != nil {
		return err
	}
	r.st = st
	return nil
}

// Planned reports whether the owner asked for the machine's last restart.
func (r *Rebooter) Planned() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	return !r.st.Left.IsZero()
}

// Ask plans or cancels a restart, and tells how things are.
func (r *Rebooter) Ask(ctx context.Context, q plan.RebootAsk) (plan.RebootStatus, error) {
	out, err := r.plan(q)
	if err != nil {
		return out, err
	}
	cs, err := r.RT.List(ctx)
	if err != nil {
		return out, err
	}
	a, ok := r.RT.(runtime.Adopter)
	for _, o := range cs {
		if !ok || !o.Running || o.Labels[runtime.LabelJob] == "true" || o.Labels[runtime.LabelManaged] == "true" {
			continue
		}
		if in, err := a.Inspect(ctx, o.ID); err == nil && in.Restart != "always" && in.Restart != "unless-stopped" {
			out.Alone = append(out.Alone, o.Name)
		}
	}
	slices.Sort(out.Alone)
	return out, nil
}

func (r *Rebooter) plan(q plan.RebootAsk) (plan.RebootStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	switch {
	case !r.st.Left.IsZero() && (q.Cancel || !q.At.IsZero()):
		return plan.RebootStatus{}, errors.New("the server is restarting already")
	case q.Cancel:
		if err := r.save(rebootState{}); err != nil {
			return plan.RebootStatus{}, err
		}
	case !q.At.IsZero():
		if q.At.Sub(r.Now()) > 8*24*time.Hour {
			return plan.RebootStatus{}, errors.New("plan it within a week")
		}
		if r.BootID() == "" {
			return plan.RebootStatus{}, errors.New("this machine does not tell its restarts apart")
		}
		if err := r.save(rebootState{At: q.At.UTC()}); err != nil {
			return plan.RebootStatus{}, err
		}
	}
	out := plan.RebootStatus{At: r.st.At, Restarting: !r.st.Left.IsZero(), Alone: []string{}}
	if r.Needed != nil {
		out.Needed = r.Needed()
	}
	if r.Busy != nil {
		out.Busy = r.Busy()
	}
	return out, nil
}

// Tick restarts the machine when it is time, and afterwards checks that all
// that ran runs again.
func (r *Rebooter) Tick(ctx context.Context) []release.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load()
	now := r.Now()
	switch {
	case !r.st.Left.IsZero() && r.st.Boot != r.BootID():
		return r.returned(ctx, now)
	case !r.st.Left.IsZero():
		if now.Sub(r.st.Left) < rebootStuck {
			return nil
		}
		return r.end(KindRebootFailed, now, "the server was told to restart and did not. Nothing was stopped; try again, or restart it at its provider")
	case r.st.At.IsZero() || now.Before(r.st.At):
		return nil
	}
	cs, err := r.RT.List(ctx)
	if err != nil && now.Sub(r.st.At) < rebootPatience {
		return nil // without Docker nobody knows what must come back
	}
	busy := ""
	if r.Busy != nil {
		busy = r.Busy()
	}
	if busy == "" && slices.ContainsFunc(cs, func(o runtime.Observed) bool { return o.Running && o.Labels[runtime.LabelJob] == "true" }) {
		busy = "a job is running"
	}
	if busy != "" {
		if now.Sub(r.st.At) < rebootPatience {
			return nil
		}
		return r.end(KindRebootFailed, now, "the planned restart did not happen: "+busy+", and was for two hours. Plan it again")
	}
	if now.Sub(r.st.At) > rebootPatience { // the agent was away at the time
		return r.end(KindRebootFailed, now, "the planned restart did not happen in time. Plan it again")
	}
	st := rebootState{Left: now, Boot: r.BootID()}
	for _, o := range cs {
		if o.Running && o.Labels[runtime.LabelJob] != "true" {
			st.Running = append(st.Running, o.Name)
		}
	}
	slices.Sort(st.Running)
	// Written first: a machine that restarts without a note would not be checked.
	if err := r.save(st); err != nil {
		return r.end(KindRebootFailed, now, "the planned restart did not happen: "+err.Error())
	}
	r.Log.Warn("restarting the server as planned", "containers", len(st.Running))
	if err := r.Reboot(ctx); err != nil && ctx.Err() == nil {
		return r.end(KindRebootFailed, now, "the server could not be restarted: "+err.Error())
	}
	return nil
}

// returned starts what did not come back, and reports once all is well or time
// is up.
func (r *Rebooter) returned(ctx context.Context, now time.Time) []release.Event {
	if r.back.IsZero() {
		r.back = now
	}
	if now.Sub(r.back) < rebootSettle {
		return nil
	}
	late := now.Sub(r.back) >= rebootGiveUp
	cs, err := r.RT.List(ctx)
	if err != nil {
		if late {
			return r.end(KindRebootFailed, now, "the server restarted, and Docker does not answer: "+err.Error())
		}
		return nil
	}
	var missing []string
	for _, name := range r.st.Running {
		i := slices.IndexFunc(cs, func(o runtime.Observed) bool { return o.Name == name })
		switch {
		case i >= 0 && cs[i].Running:
		case i < 0:
			// Replaced or removed since: the plan's business. One nobody but
			// Docker knew cannot vanish by a restart.
		case cs[i].Labels[LabelRelease] != "" && r.Serves != nil && !r.Serves(cs[i].Labels[LabelService], cs[i].Labels[LabelRelease]):
			// A version that was replaced, kept warm for a while and stopped.
		default:
			missing = append(missing, name)
			if cs[i].Labels[runtime.LabelManaged] != "true" { // those the agent starts anyway
				if err := r.RT.Start(ctx, cs[i].ID); err != nil {
					r.Log.Error("start again after the restart", "container", name, "err", err)
				}
			}
		}
	}
	if len(missing) > 0 && !late {
		return nil // looked at again with the next tick
	}
	if len(missing) > 0 {
		return r.end(KindRebootFailed, now, fmt.Sprintf("the server restarted, but these do not run again: %s", strings.Join(missing, ", ")))
	}
	return r.end(KindRebooted, now, fmt.Sprintf("the server restarted as planned; all %d containers run again. It was away for about %s",
		len(r.st.Running), r.back.Sub(r.st.Left).Round(time.Second)))
}

func (r *Rebooter) end(kind string, now time.Time, msg string) []release.Event {
	if err := r.save(rebootState{}); err != nil {
		r.Log.Error("forget the planned restart", "err", err)
		r.st = rebootState{}
	}
	r.back = time.Time{}
	return []release.Event{{ID: fmt.Sprintf("%s-%d", kind, now.UnixNano()), Service: "host", Kind: kind, Message: msg, At: now.UTC()}}
}
