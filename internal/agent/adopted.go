package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Event kinds for adopted containers (each has a ".resolved" counterpart).
const (
	KindAdoptedMissing = "incident.adopted_missing"
	KindAdoptedDrift   = "incident.adopted_drift"
	KindAdoptedDown    = "incident.adopted_down"
	// KindAdoptedSettings: a network, limit or restart policy did not apply.
	KindAdoptedSettings = "incident.adopted_settings"
)

// adoptState remembers what was reported about adopted containers, so each
// change is reported once. It is kept across restarts of the agent.
type adoptState struct {
	Missing map[string]bool   `json:"missing,omitempty"`
	Down    map[string]bool   `json:"down,omitempty"`
	Drift   map[string]string `json:"drift,omitempty"`  // name -> the drift last reported
	Failed  map[string]bool   `json:"failed,omitempty"` // live settings that did not apply
}

// pass applies the live settings of adopted containers (networks, limits,
// restart policy) and reports missing and drifted ones. It never creates,
// starts, stops, restarts or removes a container.
func (s *adoptState) pass(ctx context.Context, rt runtime.Runtime, ad runtime.Adopter, adopted []plan.Adopted) ([]release.Event, map[string]plan.ObservedAdopted) {
	for _, m := range []*map[string]bool{&s.Missing, &s.Down, &s.Failed} {
		if *m == nil {
			*m = map[string]bool{}
		}
	}
	if s.Drift == nil {
		s.Drift = map[string]string{}
	}
	// One that was released is no concern any more (the server closes what was
	// open about it); adopted again, it starts afresh.
	gone := func(name string) bool {
		return !slices.ContainsFunc(adopted, func(a plan.Adopted) bool { return a.Name == name })
	}
	for _, m := range []map[string]bool{s.Missing, s.Down, s.Failed} {
		maps.DeleteFunc(m, func(name string, _ bool) bool { return gone(name) })
	}
	maps.DeleteFunc(s.Drift, func(name, _ string) bool { return gone(name) })
	var evs []release.Event
	seen := map[string]plan.ObservedAdopted{}
	now := time.Now().UTC()
	event := func(a plan.Adopted, kind, msg string) {
		evs = append(evs, release.Event{ID: fmt.Sprintf("adopted-%s-%s-%d", a.Name, kind, now.UnixNano()),
			Service: a.Project + "-" + a.Name, Kind: kind, Message: msg, At: now})
	}
	for _, a := range adopted {
		in, err := find(ctx, rt, ad, a)
		if errors.Is(err, runtime.ErrNoContainer) {
			if !s.Missing[a.Name] {
				s.Missing[a.Name] = true
				event(a, KindAdoptedMissing, fmt.Sprintf("adopted container %s is gone; Zyphron never recreates it", a.Name))
			}
			continue
		}
		if err != nil {
			continue // Docker unreachable: try again next pass
		}
		if s.Missing[a.Name] {
			delete(s.Missing, a.Name)
			event(a, KindAdoptedMissing+".resolved", fmt.Sprintf("adopted container %s is back (%s)", a.Name, short(in.ID)))
		}
		down := !in.Running || in.Health == "unhealthy"
		switch {
		case down && !s.Down[a.Name]:
			state := "stopped"
			if in.Running {
				state = "unhealthy"
			}
			event(a, KindAdoptedDown, fmt.Sprintf("adopted container %s is %s; Zyphron never restarts it", a.Name, state))
		case !down && s.Down[a.Name]:
			event(a, KindAdoptedDown+".resolved", fmt.Sprintf("adopted container %s is running again", a.Name))
		}
		s.Down[a.Name] = down
		before := in // networks and restart policy as found, before the live changes below
		var errs []error
		for _, n := range a.Networks {
			err := rt.EnsureNetwork(ctx, n)
			if err == nil {
				err = ad.Connect(ctx, n, in.ID)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("network %s: %w", n, err))
			}
		}
		// Limits and a policy not given keep the container's own.
		if (a.MemoryMB != 0 && in.MemoryMB != a.MemoryMB) || (a.CPUs != 0 && in.CPUs != a.CPUs) || (a.Restart != "" && a.Restart != in.Restart) {
			if err := ad.Update(ctx, in.ID, a.MemoryMB, a.CPUs, a.Restart); err != nil {
				errs = append(errs, fmt.Errorf("limits: %w", err))
			}
		}
		if ctx.Err() != nil {
			return evs, seen // stopping: these failures are ours
		}
		// Tried again every pass, reported once: the message may differ each time.
		switch failed := len(errs) > 0; {
		case failed && !s.Failed[a.Name]:
			event(a, KindAdoptedSettings, fmt.Sprintf("adopted container %s keeps running, but its settings did not apply: %v", a.Name, errors.Join(errs...)))
			s.Failed[a.Name] = true
		case !failed && s.Failed[a.Name]:
			event(a, KindAdoptedSettings+".resolved", fmt.Sprintf("the settings of adopted container %s apply again", a.Name))
			s.Failed[a.Name] = false
		}
		if down {
			continue // a stopped container shows no ports: neither recorded nor compared
		}
		spec := plan.AdoptedSpec{ImageID: in.ImageID, Env: in.Env, Mounts: in.Mounts, Ports: in.Ports,
			Image: in.Image, Command: in.Command, Entrypoint: in.Entrypoint, Networks: before.Networks, Restart: before.Restart}
		seen[a.Name] = plan.ObservedAdopted{ID: in.ID, Spec: spec,
			ComposeProject: in.Labels[compose.LabelProject], ComposeService: in.Labels[compose.LabelService]}
		if a.Spec == nil {
			continue
		}
		d := drift(a, in.ID, *a.Spec, spec)
		switch {
		case d != "" && d != s.Drift[a.Name]:
			event(a, KindAdoptedDrift, fmt.Sprintf("adopted container %s differs from what was adopted: %s", a.Name, d))
		case d == "" && s.Drift[a.Name] != "":
			event(a, KindAdoptedDrift+".resolved", fmt.Sprintf("adopted container %s matches what was adopted again", a.Name))
		}
		s.Drift[a.Name] = d
	}
	return evs, seen
}

// find looks an adopted container up by id, then by its Compose labels, then
// by name.
func find(ctx context.Context, rt runtime.Runtime, ad runtime.Adopter, a plan.Adopted) (runtime.Inspected, error) {
	if a.ID != "" {
		if in, err := ad.Inspect(ctx, a.ID); !errors.Is(err, runtime.ErrNoContainer) {
			return in, err
		}
	}
	obs, err := rt.List(ctx)
	if err != nil {
		return runtime.Inspected{}, err
	}
	// By Compose labels: never a one-off (docker compose run) container, and a
	// running one before a stopped leftover.
	var stopped string
	for _, o := range obs {
		if a.ComposeProject == "" || o.Labels[compose.LabelProject] != a.ComposeProject ||
			o.Labels[compose.LabelService] != a.ComposeService || o.Labels[compose.LabelOneOff] == "True" {
			continue
		}
		if o.Running {
			return ad.Inspect(ctx, o.ID)
		}
		if stopped == "" || o.ID < stopped {
			stopped = o.ID
		}
	}
	if stopped != "" {
		return ad.Inspect(ctx, stopped)
	}
	// Docker takes a name it does not know for the start of an id: "db" could be
	// any container.
	in, err := ad.Inspect(ctx, a.Name)
	if err == nil && in.Name != a.Name {
		return runtime.Inspected{}, runtime.ErrNoContainer
	}
	return in, err
}

// isAdopted reports whether the container that was started is a, or replaces it.
func isAdopted(a plan.Adopted, s runtime.Started) bool {
	return s.Name == a.Name || (a.ComposeProject != "" && s.Labels[compose.LabelOneOff] != "True" &&
		s.Labels[compose.LabelProject] == a.ComposeProject && s.Labels[compose.LabelService] == a.ComposeService)
}

// drift describes how an adopted container differs from its recorded spec.
func drift(a plan.Adopted, id string, want, got plan.AdoptedSpec) string {
	var d []string
	if a.ID != "" && id != a.ID {
		d = append(d, fmt.Sprintf("recreated outside Zyphron (%s, was %s)", short(id), short(a.ID)))
	}
	if got.ImageID != want.ImageID {
		d = append(d, fmt.Sprintf("image %s, was %s", got.ImageID, want.ImageID))
	}
	if !slices.Equal(got.Env, want.Env) {
		d = append(d, "environment changed")
	}
	if !slices.Equal(got.Mounts, want.Mounts) {
		d = append(d, fmt.Sprintf("mounts %v, were %v", got.Mounts, want.Mounts))
	}
	if !slices.Equal(got.Ports, want.Ports) {
		d = append(d, fmt.Sprintf("ports %v, were %v", got.Ports, want.Ports))
	}
	return strings.Join(d, "; ")
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
