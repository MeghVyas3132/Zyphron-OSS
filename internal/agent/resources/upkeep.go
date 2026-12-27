package resources

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Upkeep feed kinds: what a server needs over months. Each has a ".resolved"
// counterpart. Zyphron reports these and changes nothing on the host.
const (
	KindDiskFilling     = "host.disk_filling"
	KindInodesLow       = "host.inodes_low"
	KindRebootNeeded    = "host.reboot_needed"
	KindUnitFailed      = "host.unit_failed"
	KindClockUnsynced   = "host.clock_unsynced"
	KindSecurityUpdates = "host.security_updates"
)

// Keeping is what Upkeep needs from the host besides Host.
type Keeping interface {
	Inodes(path string) (free, total uint64, err error)
	// RebootNeeded says an installed update waits for a restart.
	RebootNeeded() bool
	// SecurityUpdates is how many are not installed (ok false: unknown).
	SecurityUpdates() (n int, ok bool)
	FailedUnits(ctx context.Context) ([]string, error)
	ClockSynced(ctx context.Context) (bool, error)
}

// RebootNeeded reads Debian's and Ubuntu's flag file.
func (h ProcHost) RebootNeeded() bool {
	_, err := h.read("run/reboot-required")
	return err == nil
}

var securityLine = regexp.MustCompile(`(?m)^(\d+) (?:of these updates (?:is|are) (?:a )?standard security updates?|updates? (?:is a|are) security updates?)`)

// SecurityUpdates reads the count Ubuntu shows at login.
func (h ProcHost) SecurityUpdates() (int, bool) {
	b, err := h.read("var/lib/update-notifier/updates-available")
	if err != nil {
		return 0, false
	}
	if m := securityLine.FindSubmatch(b); m != nil {
		n, err := strconv.Atoi(string(m[1]))
		return n, err == nil
	}
	return 0, true
}

// FailedUnits lists systemd's failed units.
func (h ProcHost) FailedUnits(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "systemctl", "list-units", "--failed", "--plain", "--no-legend", "--no-pager").Output()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			out = append(out, f[0])
		}
	}
	return out, nil
}

// ClockSynced asks systemd whether the clock follows a time server.
func (h ProcHost) ClockSynced(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "--value").Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(b)) != "no", nil
}

// diskSample is a disk's free space at one moment.
type diskSample struct {
	At   time.Time `json:"at"`
	Free uint64    `json:"free"`
}

// The forecast looks at a day of hourly samples, and says nothing before it
// has six hours of them.
const (
	trendEvery  = time.Hour
	trendWindow = 24 * time.Hour
	trendMin    = 6 * time.Hour
	fillWarn    = 3 * 24 * time.Hour
)

// daysLeft forecasts when the disk is full at the rate of the samples; ok is
// false without enough of them, or when it is not filling.
func daysLeft(samples []diskSample) (time.Duration, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	first, last := samples[0], samples[len(samples)-1]
	span := last.At.Sub(first.At)
	if span < trendMin || last.Free >= first.Free {
		return 0, false
	}
	// A cleanup or one big download is a step, not a trend: the second half must
	// be filling too.
	mid := samples[len(samples)/2]
	if last.Free >= mid.Free {
		return 0, false
	}
	perHour := float64(first.Free-last.Free) / span.Hours()
	hours := float64(last.Free) / perHour
	return time.Duration(min(hours, 24*365) * float64(time.Hour)), true
}

// upkeep is the conditions of Keeping; reads of the package state are cheap,
// systemd is asked every five minutes.
func (p *Pressure) upkeep(now time.Time) []condition {
	k, ok := p.Host.(Keeping)
	if !ok {
		return nil
	}
	var out []condition
	for _, path := range p.disks() {
		if free, total, err := k.Inodes(path); err == nil && total > 0 {
			out = append(out, condition{key: "inodes:" + path, kind: KindInodesLow, on: free*100 < total*lowPercent, subject: path,
				msg: fmt.Sprintf("%s can hold few more files: %d of %d left. Space can be free and writes still fail", path, free, total)})
		}
		free, _, err := p.Host.DiskFree(path)
		if err != nil {
			continue
		}
		s := p.st.Samples[path]
		if len(s) == 0 || now.Sub(s[len(s)-1].At) >= trendEvery {
			s = append(s, diskSample{At: now, Free: free})
			for len(s) > 0 && now.Sub(s[0].At) > trendWindow {
				s = s[1:]
			}
			p.st.Samples[path] = s
		}
		left, filling := daysLeft(s)
		out = append(out, condition{key: "filling:" + path, kind: KindDiskFilling, on: filling && left < fillWarn, subject: path, hold: time.Nanosecond,
			msg: fmt.Sprintf("the disk under %s is full in about %s at the rate of the last day (%s free now)", path, inDays(left), gbs(free))})
	}
	out = append(out, condition{key: "reboot", kind: KindRebootNeeded, on: k.RebootNeeded(), hold: 24 * time.Hour,
		msg: "an installed update needs a restart of the server to take effect. Apps come back by themselves; choose a quiet moment"})
	if n, ok := k.SecurityUpdates(); ok {
		out = append(out, condition{key: "security", kind: KindSecurityUpdates, on: n > 0, hold: 7 * 24 * time.Hour,
			msg: fmt.Sprintf("%d security updates of the operating system are waiting. Install them (sudo apt upgrade), or turn on unattended-upgrades", n)})
	}
	if now.Sub(p.asked) >= 5*time.Minute {
		p.asked = now
		ctx := context.Background()
		p.systemd = nil
		if units, err := k.FailedUnits(ctx); err == nil {
			p.systemd = append(p.systemd, condition{key: "units", kind: KindUnitFailed, on: len(units) > 0, hold: 5 * time.Minute,
				msg: "systemd units have failed: " + strings.Join(units[:min(len(units), 8)], ", ") + ". See systemctl status on the server"})
		}
		if synced, err := k.ClockSynced(ctx); err == nil {
			p.systemd = append(p.systemd, condition{key: "clock", kind: KindClockUnsynced, on: !synced, hold: time.Hour,
				msg: "the server's clock is not synchronised: certificates, logins and backups fail when it drifts"})
		}
	}
	return append(out, p.systemd...)
}

func inDays(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%.0f hours", d.Hours())
	}
	return fmt.Sprintf("%.0f days", d.Hours()/24)
}

// disks is Paths without those on a filesystem already listed: the defaults
// are usually one disk, which is one problem.
func (p *Pressure) disks() []string {
	var out []string
	seen := map[[2]uint64]bool{}
	for _, path := range p.Paths {
		free, total, err := p.Host.DiskFree(path)
		if err != nil || total == 0 || seen[[2]uint64{free >> 24, total}] {
			continue
		}
		seen[[2]uint64{free >> 24, total}] = true
		out = append(out, filepath.Clean(path))
	}
	return out
}

// DiskFilling reports whether a watched disk is under 20 % free: time to
// clean up earlier than usual.
func (p *Pressure) DiskFilling() bool {
	for _, path := range p.Paths {
		if free, total, err := p.Host.DiskFree(path); err == nil && total > 0 && free*100 < total*20 {
			return true
		}
	}
	return false
}
