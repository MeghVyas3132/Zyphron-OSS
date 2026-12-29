package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // a window is in the owner's time zone, which a small server may not know

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/upgrade"
)

// Event kinds of Zyphron's own updates.
const (
	KindUpdateAvailable = "update.available"
	KindUpdated         = "update.done"
	KindUpdateFailed    = "update.failed" // the version before runs again, or still
)

const (
	updateCheck     = 6 * time.Hour
	updateCheckMain = 5 * time.Minute
	updateWindow    = 2 * time.Hour
	updateTries     = 3 // never again by itself
	updateRevive    = 2 * time.Minute
)

// updateAgain is how long to wait after the first try that changed nothing, such
// as a download that failed, and after every later one.
var updateAgain = [...]time.Duration{time.Hour, 24 * time.Hour}

// Updates follows a channel of Zyphron's own versions. It only decides when;
// the update itself runs in a process of its own (internal/upgrade).
type Updates struct {
	Dir     string // journal, dumps
	Path    string // settings
	Version string // the running one
	Unable  string // why this install cannot update itself ("": it can)
	Latest  func(ctx context.Context, channel string) (upgrade.Build, error)
	Launch  func(ctx context.Context, b upgrade.Build) error
	Revive  func(ctx context.Context) error // an update that nobody carries on
	Busy    func() string
	Now     func() time.Time
	Log     *slog.Logger

	mu       sync.Mutex
	loaded   bool
	checking bool
	launched time.Time
	revived  time.Time
	st       updateState
	alive    upgrade.Alive
}

type updateState struct {
	plan.UpdatePolicy
	Found    upgrade.Build  `json:"found"`
	Checked  time.Time      `json:"checked"`
	Trouble  string         `json:"trouble,omitempty"` // the last check failed
	Now      bool           `json:"now,omitempty"`     // the owner said: install it
	Told     string         `json:"told,omitempty"`    // version announced
	Tries    map[string]int `json:"tries,omitempty"`   // of versions that failed
	Again    time.Time      `json:"again,omitzero"`    // and not before this
	Ran      string         `json:"ran,omitempty"`     // the version of this agent, last time
	Reported time.Time      `json:"reported"`          // end of the last update told about
	Edge     time.Time      `json:"edge"`              // end of the last change of Caddy told about
}

func (u *Updates) load() {
	if u.loaded {
		return
	}
	u.loaded = true
	if u.Now == nil {
		u.Now = time.Now
	}
	if u.Log == nil {
		u.Log = slog.New(slog.DiscardHandler)
	}
	if err := loadJSON(u.Path, &u.st); err != nil {
		u.Log.Error("update settings unreadable; starting afresh", "err", err)
		u.st = updateState{}
	}
	u.st.Channel = cmp.Or(u.st.Channel, upgrade.Stable)
	u.st.Mode = cmp.Or(u.st.Mode, plan.UpdateTell)
	if u.st.Tries == nil {
		u.st.Tries = map[string]int{}
	}
	if u.st.Ran != u.Version {
		if upgrade.Older(u.Version, u.st.Ran) {
			u.st.Tries[u.st.Ran] = updateTries // taken back by its owner, or by the updater
		}
		u.st.Ran = u.Version
		u.save()
	}
}

func (u *Updates) save() {
	if err := saveJSON(u.Path, u.st); err != nil {
		u.Log.Error("save the update settings", "err", err)
	}
}

// available is the found build when it is newer than what runs.
func (u *Updates) available() upgrade.Build {
	if u.st.Found.Version != "" && upgrade.Older(u.Version, u.st.Found.Version) {
		return u.st.Found
	}
	return upgrade.Build{}
}

// Ask changes the policy, checks or installs, and tells how things are.
func (u *Updates) Ask(ctx context.Context, q plan.UpdateAsk) (plan.UpdateStatus, error) {
	u.mu.Lock()
	u.load()
	if p := q.Policy; p != nil {
		if err := checkPolicy(*p); err != nil {
			u.mu.Unlock()
			return plan.UpdateStatus{}, err
		}
		if p.Channel != u.st.Channel {
			u.st.Found, u.st.Checked, u.st.Trouble = upgrade.Build{}, time.Time{}, ""
		}
		u.st.UpdatePolicy, u.st.Now = *p, false
		u.save()
	}
	check := q.Check || q.Install || u.st.Checked.IsZero()
	u.mu.Unlock()
	if check && u.Unable == "" {
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		u.check(cctx)
		cancel()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	j, err := upgrade.ReadJournal(u.Dir)
	if err != nil {
		return plan.UpdateStatus{}, err
	}
	if q.Install {
		switch {
		case u.Unable != "":
			return plan.UpdateStatus{}, errors.New(u.Unable)
		case !j.Over():
			return plan.UpdateStatus{}, errors.New("an update is being installed already")
		case u.available().Version == "":
			return plan.UpdateStatus{}, errors.New(cmp.Or(u.st.Trouble, "there is nothing newer to install"))
		}
		u.st.Now = true
		u.save()
	}
	if q.Cancel {
		u.st.Now = false
		u.save()
	}
	return u.status(j), nil
}

func checkPolicy(p plan.UpdatePolicy) error {
	if !slices.Contains([]string{upgrade.Stable, upgrade.Beta, upgrade.Main}, p.Channel) {
		return fmt.Errorf("channel %q: want stable, beta or main", p.Channel)
	}
	switch p.Mode {
	case plan.UpdateOff, plan.UpdateTell, plan.UpdateAlways:
		return nil
	case plan.UpdateWindow:
	default:
		return fmt.Errorf("mode %q: want off, tell, window or always", p.Mode)
	}
	if _, err := time.Parse("15:04", p.At); err != nil {
		return fmt.Errorf("at %q: want a time of day, such as 03:30", p.At)
	}
	if _, err := time.LoadLocation(p.Zone); err != nil {
		return fmt.Errorf("zone %q: want a time zone, such as Europe/Paris", p.Zone)
	}
	return nil
}

func (u *Updates) status(j upgrade.Journal) plan.UpdateStatus {
	b := u.available()
	st := plan.UpdateStatus{Version: u.Version, UpdatePolicy: u.st.UpdatePolicy, Available: b.Version, Notes: b.Notes,
		Checked: u.st.Checked, Trouble: u.st.Trouble, Unable: u.Unable, Waiting: u.st.Now}
	if !j.Over() || u.starting() {
		st.Installing, st.Step, st.Waiting = cmp.Or(j.Build.Version, b.Version), cmp.Or(j.Step, upgrade.StepPrepare), false
		if j.Over() {
			st.Installing, st.Step = b.Version, upgrade.StepPrepare
		}
	} else if j.Step != "" {
		st.Last = &plan.UpdateResult{Version: j.Build.Version, From: j.From, OK: j.Step == upgrade.StepDone, Why: j.Why, Ended: j.Ended}
	}
	if st.Waiting && u.Busy != nil {
		st.Busy = u.Busy()
	}
	return st
}

// starting: handed over a moment ago, and the updater has not written yet.
func (u *Updates) starting() bool {
	return !u.launched.IsZero() && u.Now().Sub(u.launched) < time.Minute
}

func (u *Updates) check(ctx context.Context) {
	u.mu.Lock()
	if u.checking {
		u.mu.Unlock()
		return
	}
	u.checking = true
	channel := u.st.Channel
	u.mu.Unlock()
	b, err := u.Latest(ctx, channel)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.checking = false
	if channel != u.st.Channel {
		return
	}
	u.st.Checked, u.st.Trouble = u.Now().UTC(), ""
	if err != nil {
		u.st.Trouble = err.Error()
	} else {
		u.st.Found = b
	}
	u.save()
}

// Tick checks, tells and installs. Checks run off the agent's loop.
func (u *Updates) Tick(ctx context.Context) []release.Event {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.load()
	now := u.Now()
	j, err := upgrade.ReadJournal(u.Dir)
	if err != nil {
		u.Log.Error("the last update's record", "err", err)
		return nil
	}
	if !j.Over() {
		if u.revived.IsZero() {
			u.revived = now // it has a while to come back by itself
		} else if now.Sub(u.revived) >= updateRevive && u.Revive != nil {
			u.revived = now
			if err := u.Revive(ctx); err != nil {
				u.Log.Error("carry the unfinished update on", "err", err)
			}
		}
		return nil // the updater is at it
	}
	u.revived = time.Time{}
	var out []release.Event
	if j.Step != "" && !j.Ended.Equal(u.st.Reported) {
		u.launched = time.Time{}
		out = append(out, u.report(j, now))
	}
	if r, err := upgrade.ReadEdge(u.Dir); err != nil {
		u.Log.Error("the last change of Caddy's record", "err", err)
	} else if !r.Ended.Equal(u.st.Edge) {
		u.st.Edge = r.Ended
		u.save()
		if r.OK {
			out = append(out, u.event(KindUpdated, "caddy", now, "Zyphron's Caddy was replaced by "+r.Image+"; the sites stayed online"))
		} else {
			out = append(out, u.event(KindUpdateFailed, "caddy", now, fmt.Sprintf("Zyphron's Caddy was not replaced by %s: %s", r.Image, strings.TrimRight(r.Why, ". "))))
		}
	}
	if u.Unable != "" || u.starting() {
		return out
	}
	every := updateCheck
	if u.st.Channel == upgrade.Main {
		every = updateCheckMain
	}
	if u.st.Mode != plan.UpdateOff && now.Sub(u.st.Checked) >= every {
		go func() {
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			u.check(cctx)
		}()
		return out
	}
	b := u.available()
	if b.Version == "" {
		return out
	}
	if u.st.Mode == plan.UpdateTell && u.st.Told != b.Version {
		u.st.Told = b.Version
		u.save()
		out = append(out, u.event(KindUpdateAvailable, b.Version, now, fmt.Sprintf("Zyphron %s is out; this server runs %s. Install it on the page of the server, or with: zyphron update install", b.Version, u.Version)))
	}
	tries := u.st.Tries[b.Version]
	if !u.st.Now && (!u.due(now) || tries >= updateTries || tries > 0 && now.Before(u.st.Again)) {
		return out
	}
	if u.Busy != nil && u.Busy() != "" {
		return out
	}
	u.st.Now = false
	if tries < len(updateAgain) {
		u.st.Tries[b.Version]++ // forgotten once it runs
	}
	u.st.Again = now.Add(updateAgain[min(tries, len(updateAgain)-1)])
	u.save()
	u.launched = now
	u.Log.Warn("updating Zyphron", "from", u.Version, "to", b.Version)
	if err := u.Launch(ctx, b); err != nil {
		u.launched = time.Time{}
		out = append(out, u.event(KindUpdateFailed, b.Version, now, fmt.Sprintf("Zyphron %s could not be installed: %v. %s goes on running", b.Version, err, u.Version)))
	}
	return out
}

// due reports whether the policy installs by itself now.
func (u *Updates) due(now time.Time) bool {
	switch u.st.Mode {
	case plan.UpdateAlways:
		return true
	case plan.UpdateWindow:
		at, err1 := time.Parse("15:04", u.st.At)
		zone, err2 := time.LoadLocation(u.st.Zone)
		if err1 != nil || err2 != nil {
			return false
		}
		n := now.In(zone)
		for _, day := range []int{n.Day(), n.Day() - 1} { // a window can begin before midnight
			from := time.Date(n.Year(), n.Month(), day, at.Hour(), at.Minute(), 0, 0, zone)
			if !n.Before(from) && n.Sub(from) < updateWindow {
				return true
			}
		}
	}
	return false
}

func (u *Updates) report(j upgrade.Journal, now time.Time) release.Event {
	u.st.Reported = j.Ended
	v := j.Build.Version
	defer u.save()
	if j.Step == upgrade.StepDone {
		clear(u.st.Tries)
		return u.event(KindUpdated, v, now, fmt.Sprintf("Zyphron was updated from %s to %s in %s", j.From, v, j.Ended.Sub(j.Started).Round(time.Second)))
	}
	still := "nothing had changed yet, and " + j.From + " goes on running"
	if j.Touched {
		u.st.Tries[v] = updateTries // it is not going to get better by itself
		still = j.From + " runs again"
	}
	return u.event(KindUpdateFailed, v, now, fmt.Sprintf("Zyphron %s was not installed: %s. In short: %s", v, strings.TrimRight(j.Why, ". "), still))
}

func (u *Updates) event(kind, version string, now time.Time, msg string) release.Event {
	return release.Event{ID: fmt.Sprintf("%s-%s-%d", kind, version, now.UnixNano()), Service: "host", Kind: kind, Message: msg, At: now.UTC()}
}

// Passed tells the updater that this version works: it looked at the host, with
// trouble in errs, and, if synced, the server took its report.
func (u *Updates) Passed(errs []string, synced bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now().UTC()
	if synced {
		u.alive.Synced = now
	} else {
		u.alive.At, u.alive.Errors = now, errs
	}
	u.alive.Version, u.alive.Busy = u.Version, ""
	if u.Busy != nil {
		u.alive.Busy = u.Busy()
	}
	if err := saveJSON(filepath.Join(u.Dir, "alive.json"), u.alive); err != nil && u.Log != nil {
		u.Log.Error("say that the agent works", "err", err)
	}
}
