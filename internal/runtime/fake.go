package runtime

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Fake is an in-memory Runtime for tests. Like Docker, it refuses duplicate
// container names. Calls records every mutating call in order, e.g.
// "create web-1a2b", "start <id>", "stop <id>".
type Fake struct {
	mu          sync.Mutex
	next        int
	containers  map[string]*Observed
	networks    map[string]bool
	failPull    map[string]bool
	failStart   map[string]bool
	unhealthy   map[string]bool
	crashAfter  map[string]int // image -> healthy checks left before the container exits
	images      map[string]bool
	blockPull   map[string]chan struct{}
	detail      map[string]*Inspected // containers seeded with AddInspected
	imageDefs   map[string]ImageDefaults
	failConnect map[string]bool
	memory      map[string]int // container id -> limit in MB, of those made with Create
	onRestart   func(image string)
	broken      map[string]bool // containers that never start again
	listErr     error
	Calls       []string
}

// NewFake returns an empty fake runtime.
func NewFake() *Fake {
	return &Fake{
		containers: map[string]*Observed{}, networks: map[string]bool{},
		failPull: map[string]bool{}, failStart: map[string]bool{}, unhealthy: map[string]bool{},
		crashAfter: map[string]int{}, images: map[string]bool{}, blockPull: map[string]chan struct{}{},
		memory: map[string]int{}, broken: map[string]bool{},
	}
}

// FailPull makes every pull of image fail.
func (f *Fake) FailPull(image string) { f.mu.Lock(); f.failPull[image] = true; f.mu.Unlock() }

// FailStart makes starting any container created from image fail.
func (f *Fake) FailStart(image string) { f.mu.Lock(); f.failStart[image] = true; f.mu.Unlock() }

// RecoverStart undoes FailStart.
func (f *Fake) RecoverStart(image string) { f.mu.Lock(); delete(f.failStart, image); f.mu.Unlock() }

// BreakContainer makes every later start of this one container fail.
func (f *Fake) BreakContainer(id string) { f.mu.Lock(); f.broken[id] = true; f.mu.Unlock() }

// Pause is docker pause: the container cannot be started, only unpaused.
func (f *Fake) Pause(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.containers[id]; ok {
		o.Running, o.State, f.broken[id] = false, "paused", true
	}
}

// Unhealthy makes containers created from image never report healthy.
func (f *Fake) Unhealthy(image string) { f.mu.Lock(); f.unhealthy[image] = true; f.mu.Unlock() }

// OnRestart is called with the image of every container Restart restarts.
func (f *Fake) OnRestart(fn func(image string)) { f.mu.Lock(); f.onRestart = fn; f.mu.Unlock() }

// FailList makes List fail with err (nil: work again), like a stopped Docker.
func (f *Fake) FailList(err error) { f.mu.Lock(); f.listErr = err; f.mu.Unlock() }

// Restart restarts a container in place.
func (f *Fake) Restart(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	o, ok := f.containers[id]
	if !ok {
		f.mu.Unlock()
		return fmt.Errorf("restart %s: no such container", id)
	}
	o.Running = true
	f.Calls = append(f.Calls, "restart "+o.Name)
	fn, image := f.onRestart, o.Image
	f.mu.Unlock()
	if fn != nil {
		fn(image)
	}
	return nil
}

// Signal ends a container (KILL) or only notes the signal.
func (f *Fake) Signal(_ context.Context, id, signal string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.containers[id]
	if !ok {
		return fmt.Errorf("signal %s: no such container", id)
	}
	f.Calls = append(f.Calls, signal+" "+o.Name)
	if signal == "KILL" {
		o.Running = false
	}
	return nil
}

// RemoveImage deletes a local image unless a container uses it.
func (f *Fake) RemoveImage(_ context.Context, ref string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.containers {
		if o.Image == ref {
			return 0, fmt.Errorf("remove image %s: in use", ref)
		}
	}
	delete(f.images, ref)
	f.Calls = append(f.Calls, "rmi "+ref)
	return 1 << 30, nil
}

// Add seeds a container that exists outside the agent's control.
func (f *Fake) Add(o Observed) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o.ID == "" {
		f.next++
		o.ID = fmt.Sprintf("seed%d", f.next)
	}
	f.containers[o.ID] = &o
	return o.ID
}

// Kill removes a container without going through the agent, like `docker rm -f`.
func (f *Fake) Kill(id string) { f.mu.Lock(); delete(f.containers, id); f.mu.Unlock() }

// Get returns a copy of a container by ID.
func (f *Fake) Get(id string) (Observed, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.containers[id]
	if !ok {
		return Observed{}, false
	}
	return *o, true
}

func (f *Fake) List(context.Context) ([]Observed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]Observed, 0, len(f.containers))
	for _, o := range f.containers {
		c := *o
		c.Labels = maps.Clone(o.Labels)
		if d, ok := f.detail[c.ID]; ok {
			c.Networks = slices.Clone(d.Networks)
		}
		out = append(out, c)
	}
	return out, nil
}

// BlockPull makes pulls of image wait until the returned func is called (a
// large image on a slow link).
func (f *Fake) BlockPull(image string) (release func()) {
	ch := make(chan struct{})
	f.mu.Lock()
	f.blockPull[image] = ch
	f.mu.Unlock()
	return func() { close(ch) }
}

func (f *Fake) Pull(ctx context.Context, image string) error {
	f.mu.Lock()
	ch := f.blockPull[image]
	f.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "pull "+image)
	if f.failPull[image] {
		return fmt.Errorf("pull %s: fake failure", image)
	}
	f.images[image] = true
	return nil
}

// CrashAfter makes containers of image pass n health checks, then exit.
func (f *Fake) CrashAfter(image string, n int) { f.mu.Lock(); f.crashAfter[image] = n; f.mu.Unlock() }

// Recover undoes Unhealthy for image.
func (f *Fake) Recover(image string) { f.mu.Lock(); delete(f.unhealthy, image); f.mu.Unlock() }

// AddImage marks image as present locally.
func (f *Fake) AddImage(image string) { f.mu.Lock(); f.images[image] = true; f.mu.Unlock() }

// HasImage reports whether image is present locally.
func (f *Fake) HasImage(_ context.Context, image string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[image], nil
}

func (f *Fake) Create(_ context.Context, c plan.Container, labels map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.containers {
		if o.Name == c.Name {
			return "", fmt.Errorf("create %s: name already in use", c.Name)
		}
	}
	f.next++
	id := fmt.Sprintf("c%d", f.next)
	f.containers[id] = &Observed{ID: id, Name: c.Name, Image: c.Image, Labels: maps.Clone(labels),
		Networks: slices.Sorted(slices.Values(c.Networks))}
	f.memory[id] = c.MemoryMB
	f.Calls = append(f.Calls, "create "+c.Name)
	return id, nil
}

func (f *Fake) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.containers[id]
	if !ok {
		return fmt.Errorf("start %s: no such container", id)
	}
	f.Calls = append(f.Calls, "start "+id)
	if f.failStart[o.Image] || f.broken[id] {
		return fmt.Errorf("start %s: fake failure", id)
	}
	o.Running = true
	return nil
}

func (f *Fake) Stop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "stop "+id)
	if o, ok := f.containers[id]; ok {
		o.Running = false
	}
	return nil
}

func (f *Fake) Remove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, "remove "+id)
	delete(f.containers, id)
	return nil
}

func (f *Fake) EnsureNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	f.networks[name] = true
	f.mu.Unlock()
	return nil
}

func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	delete(f.networks, name)
	f.mu.Unlock()
	return nil
}

// HasNetwork reports whether EnsureNetwork created name.
func (f *Fake) HasNetwork(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.networks[name]
}

func (f *Fake) Healthy(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.containers[id]
	if !ok {
		return false, fmt.Errorf("inspect %s: no such container", id)
	}
	if n, ok := f.crashAfter[o.Image]; ok && o.Running {
		if n <= 0 {
			o.Running = false
			return false, nil
		}
		f.crashAfter[o.Image] = n - 1
	}
	return o.Running && !f.unhealthy[o.Image], nil
}

var _ Runtime = (*Fake)(nil)
var _ Runtime = (*Docker)(nil)
var _ Networker = (*Fake)(nil)
var _ Networker = (*Docker)(nil)

// AddInspected seeds a container Zyphron did not create, with its full detail
// (for the Adopter methods).
func (f *Fake) AddInspected(in Inspected) string {
	id := f.Add(Observed{ID: in.ID, Name: in.Name, Image: in.Image, Labels: in.Labels, Running: in.Running})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.detail == nil {
		f.detail = map[string]*Inspected{}
	}
	in.ID = id
	f.detail[id] = &in
	return id
}

// SetDetail changes a seeded container's detail (drift, a restart).
func (f *Fake) SetDetail(id string, change func(*Inspected)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.detail[id]; ok {
		change(d)
		if o, ok := f.containers[id]; ok {
			o.Running, o.Image = d.Running, d.Image
		}
	}
}

// Inspect implements Adopter: by id, then by name.
func (f *Fake) Inspect(_ context.Context, ref string) (Inspected, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, o := range f.containers {
		if id != ref && o.Name != ref {
			continue
		}
		in := Inspected{ID: id, Name: o.Name, Image: o.Image, Labels: maps.Clone(o.Labels), Running: o.Running, MemoryMB: f.memory[id]}
		if d, ok := f.detail[id]; ok {
			in = *d
			in.Labels = maps.Clone(d.Labels)
			in.Networks = slices.Clone(d.Networks)
		}
		return in, nil
	}
	return Inspected{}, fmt.Errorf("%s: %w", ref, ErrNoContainer)
}

// Connect implements Adopter and Networker.
func (f *Fake) Connect(_ context.Context, network, id string, _ ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.containers[id]
	if !ok {
		return fmt.Errorf("%s: %w", id, ErrNoContainer)
	}
	if f.failConnect[network] {
		return fmt.Errorf("connect %s to %s: fake failure", id, network)
	}
	nets := &o.Networks
	if d, ok := f.detail[id]; ok {
		nets = &d.Networks
	}
	if !slices.Contains(*nets, network) {
		*nets = slices.Sorted(slices.Values(append(slices.Clone(*nets), network)))
		f.Calls = append(f.Calls, "connect "+network+" "+id)
	}
	return nil
}

// FailConnect makes connecting to network fail (fail false: work again).
func (f *Fake) FailConnect(network string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failConnect == nil {
		f.failConnect = map[string]bool{}
	}
	f.failConnect[network] = fail
}

// Disconnect implements Networker.
func (f *Fake) Disconnect(_ context.Context, network, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.containers[id]; ok {
		o.Networks = slices.DeleteFunc(slices.Clone(o.Networks), func(n string) bool { return n == network })
		f.Calls = append(f.Calls, "disconnect "+network+" "+id)
	}
	return nil
}

// ManagedNetworks implements Networker.
func (f *Fake) ManagedNetworks(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.networks)), nil
}

// Update implements Adopter.
func (f *Fake) Update(_ context.Context, id string, memoryMB int, cpus float64, restart string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.memory[id]; ok {
		if memoryMB != 0 {
			f.memory[id] = memoryMB
		}
		f.Calls = append(f.Calls, "update "+id)
		return nil
	}
	d, ok := f.detail[id]
	if !ok {
		return fmt.Errorf("%s: %w", id, ErrNoContainer)
	}
	if memoryMB != 0 {
		d.MemoryMB = memoryMB
	}
	if cpus != 0 {
		d.CPUs = cpus
	}
	if restart != "" {
		d.Restart = restart
	}
	f.Calls = append(f.Calls, "update "+id)
	return nil
}

// SetImageDefaults sets what ImageDefaults returns for image.
func (f *Fake) SetImageDefaults(image string, d ImageDefaults) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imageDefs == nil {
		f.imageDefs = map[string]ImageDefaults{}
	}
	f.imageDefs[image] = d
}

// ImageDefaults returns what SetImageDefaults set (zero otherwise).
func (f *Fake) ImageDefaults(_ context.Context, image string) (ImageDefaults, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.imageDefs[image], nil
}
