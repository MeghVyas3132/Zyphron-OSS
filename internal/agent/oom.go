package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// KindIncidentOOM is the incident opened when a service keeps being
// OOM-killed and its memory cannot be raised.
const KindIncidentOOM = "incident.oom"

// memoryReserveMB is kept free for the host when judging headroom.
const memoryReserveMB = 512

// oomHandler applies the OOM rule to the kills the agent sees. A raise is the
// server's decision (its model, admission and plan stay the source of truth);
// when the rule or the server says no, the agent opens an incident.
type oomHandler struct {
	Rule     *resources.OOMRule
	Headroom func() int // host memory free for raises, in MB
	Raise    func(ctx context.Context, service string, mb int, why string) error
	Now      func() time.Time
}

// Kill records an OOM kill of a container of service (a plan service ID) and
// returns the events it leads to.
func (h *oomHandler) Kill(ctx context.Context, current plan.Plan, service string, at time.Time) []release.Event {
	cur := 0
	for _, s := range current.Services {
		if s.ID() != service {
			continue
		}
		v := s.Candidate
		if v == nil {
			v = s.Stable
		}
		if v != nil {
			cur = v.Container.MemoryMB
		}
	}
	if cur == 0 { // not a plan service (a system component), or no limit to raise
		return nil
	}
	h.Rule.Observe(service, at)
	now := at
	if h.Now != nil {
		now = h.Now()
	}
	// The ceiling is the server's to enforce: it refuses a raise above it.
	d := h.Rule.Decide(service, now, cur, math.MaxInt32, h.Headroom())
	why := d.Why
	switch {
	case d.Raise > 0:
		err := h.Raise(ctx, service, d.Raise, d.Why)
		if err == nil {
			return nil // the server records resource.raised
		}
		why = fmt.Sprintf("%s; the server refused the raise: %v", strings.SplitN(d.Why, ":", 2)[0], err)
	case !d.Incident:
		return nil
	}
	return []release.Event{{ID: fmt.Sprintf("%s-oom-%d", service, now.UnixNano()), Service: service,
		Kind: KindIncidentOOM, Message: why, At: now.UTC()}}
}

// headroomMB is MemAvailable from /proc/meminfo less a reserve for the host;
// 0 when it cannot be read.
func headroomMB(meminfo io.Reader) int {
	sc := bufio.NewScanner(meminfo)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && f[0] == "MemAvailable:" {
			kb, err := strconv.Atoi(f[1])
			if err != nil {
				return 0
			}
			return max(kb/1024-memoryReserveMB, 0)
		}
	}
	return 0
}

// RaiseMemory asks the server to raise a service's memory limit.
func (c Client) RaiseMemory(ctx context.Context, service string, mb int, why string) error {
	resp, err := c.do(ctx, "POST", "/v1/agent/resources", map[string]any{"service": service, "memory_mb": mb, "why": why}, 10*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
