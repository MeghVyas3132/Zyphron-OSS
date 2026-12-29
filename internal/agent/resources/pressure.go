package resources

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Host pressure feed kinds; each has a ".resolved" counterpart.
const (
	KindMemoryLow   = "host.memory_low"
	KindDiskLow     = "host.disk_low"
	KindCPUPressure = "host.cpu_pressure"
)

// Thresholds: under 10 % of memory available or of disk free, or processes
// waiting for CPU more than half the time (PSI some avg60).
const (
	lowPercent      = 10
	cpuPressureOver = 50.0
)

// Host reads the machine's memory, disk and CPU pressure.
type Host interface {
	Memory() (total, available uint64, err error)
	DiskFree(path string) (free, total uint64, err error)
	CPUPressure() (avg60 float64, err error)
}

// ProcHost reads Linux's /proc under Root ("" or "/" for the real one).
type ProcHost struct{ Root string }

func (h ProcHost) read(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join("/", h.Root, name)) //nolint:gosec // fixed /proc paths
}

// Memory reads MemTotal and MemAvailable.
func (h ProcHost) Memory() (total, available uint64, err error) {
	b, err := h.read("proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	kb := MemInfoKB(string(b))
	total, available = kb["MemTotal"]*1024, kb["MemAvailable"]*1024
	if total == 0 {
		return 0, 0, fmt.Errorf("no MemTotal in %s", filepath.Join(h.Root, "proc/meminfo"))
	}
	return total, available, nil
}

// MemInfoKB reads /proc/meminfo's "Name: <n> kB" lines (values in KiB).
func MemInfoKB(meminfo string) map[string]uint64 {
	out := map[string]uint64{}
	sc := bufio.NewScanner(strings.NewReader(meminfo))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		if kb, err := strconv.ParseUint(f[1], 10, 64); err == nil {
			out[strings.TrimSuffix(f[0], ":")] = kb
		}
	}
	return out
}

// MemInfoMB is a /proc/meminfo field in MiB (0 when absent).
func MemInfoMB(meminfo, field string) int {
	return int(min(MemInfoKB(meminfo)[field]/1024, math.MaxInt32)) //nolint:gosec // clamped to MaxInt32
}

// CPUPressure is PSI's "some avg60" for CPU: the share of the last minute in
// which some runnable task waited for a CPU.
func (h ProcHost) CPUPressure() (float64, error) { return h.cpuPressure("avg60=") }

// CPUPressureNow is the same for the last ten seconds.
func (h ProcHost) CPUPressureNow() (float64, error) { return h.cpuPressure("avg10=") }

func (h ProcHost) cpuPressure(avg string) (float64, error) {
	b, err := h.read("proc/pressure/cpu")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		for _, f := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(f, avg); ok {
				return strconv.ParseFloat(v, 64)
			}
		}
	}
	return 0, fmt.Errorf("no some average in /proc/pressure/cpu")
}

// Pressure turns host readings into events: a condition must last Hold before
// it is reported, and is reported resolved once when it ends.
type Pressure struct {
	Host  Host
	Paths []string      // filesystems to watch
	Hold  time.Duration // default 15 min

	// StatePath keeps what was reported across restarts of the agent, so
	// nothing is reported twice or stays open for ever ("": in memory).
	StatePath string

	st      *pressureState
	asked   time.Time   // systemd was last asked
	systemd []condition // its answers
}

type pressureState struct {
	Since    map[string]time.Time    `json:"since"` // condition -> first seen (this spell)
	Reported map[string]bool         `json:"reported"`
	Samples  map[string][]diskSample `json:"samples"`
}

func (p *Pressure) load() {
	if p.st != nil {
		return
	}
	p.st = &pressureState{}
	if p.StatePath != "" {
		if b, err := os.ReadFile(p.StatePath); err == nil && json.Unmarshal(b, p.st) != nil {
			p.st = &pressureState{}
		}
	}
	if p.st.Since == nil {
		p.st.Since = map[string]time.Time{}
	}
	if p.st.Reported == nil {
		p.st.Reported = map[string]bool{}
	}
	if p.st.Samples == nil {
		p.st.Samples = map[string][]diskSample{}
	}
}

func (p *Pressure) save() {
	if p.StatePath == "" {
		return
	}
	b, err := json.Marshal(p.st)
	if err != nil {
		return
	}
	tmp := p.StatePath + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p.StatePath)
	}
}

// Read is the host now, for the dashboard; nil when its memory cannot be read
// (not Linux).
func (p *Pressure) Read() *plan.HostReading {
	total, avail, err := p.Host.Memory()
	if err != nil {
		return nil
	}
	out := &plan.HostReading{CPUs: runtime.NumCPU(), MemoryTotal: total, MemoryAvailable: avail}
	out.CPUPressure, _ = p.Host.CPUPressure() // 0 on kernels without PSI
	for _, path := range p.Paths {
		if free, size, err := p.Host.DiskFree(path); err == nil && size > 0 {
			out.Disks = append(out.Disks, plan.DiskReading{Path: path, Total: size, Free: free})
		}
	}
	return out
}

type condition struct {
	key, kind, msg string
	on             bool
	hold           time.Duration // 0: the Pressure's
	subject        string        // which one, when a kind has several (a disk)
}

// Check reads the host at now and returns the events due.
func (p *Pressure) Check(now time.Time) []release.Event {
	p.load()
	defer p.save()
	hold := p.Hold
	if hold == 0 {
		hold = 15 * time.Minute
	}
	var conds []condition
	if total, avail, err := p.Host.Memory(); err == nil && total > 0 {
		conds = append(conds, condition{key: "memory", kind: KindMemoryLow, on: avail*100 < total*lowPercent,
			msg: fmt.Sprintf("host memory low: %s available of %s", gbs(avail), gbs(total))})
	}
	for _, path := range p.disks() {
		if free, total, err := p.Host.DiskFree(path); err == nil && total > 0 {
			conds = append(conds, condition{key: "disk:" + path, kind: KindDiskLow, on: free*100 < total*lowPercent, subject: path,
				msg: fmt.Sprintf("disk low on %s: %s free of %s", path, gbs(free), gbs(total))})
		}
	}
	if cpu, err := p.Host.CPUPressure(); err == nil {
		conds = append(conds, condition{key: "cpu", kind: KindCPUPressure, on: cpu > cpuPressureOver,
			msg: fmt.Sprintf("CPU pressure: tasks waited for a CPU %.0f %% of the last minute", cpu)})
	}
	conds = append(conds, p.upkeep(now)...)
	var out []release.Event
	for _, c := range conds {
		wait := c.hold
		if wait == 0 {
			wait = hold
		}
		off := "off:" + c.key
		switch {
		case c.on:
			delete(p.st.Since, off)
			first, ok := p.st.Since[c.key]
			if !ok {
				p.st.Since[c.key] = now
				first = now
			}
			if !p.st.Reported[c.key] && now.Sub(first) >= wait {
				p.st.Reported[c.key] = true
				out = append(out, hostEvent(c, c.kind, c.msg+spell(c, now.Sub(first)), now))
			}
		default:
			delete(p.st.Since, c.key)
			if p.st.Reported[c.key] {
				// A reading near the limit goes to and fro: it is over once it has
				// been over as long as it had to last.
				if c.hold == 0 {
					since, ok := p.st.Since[off]
					if !ok {
						p.st.Since[off], since = now, now
					}
					if now.Sub(since) < wait {
						continue
					}
				}
				delete(p.st.Since, off)
				delete(p.st.Reported, c.key)
				out = append(out, hostEvent(c, c.kind+".resolved", resolved(c), now))
			}
		}
	}
	return out
}

func hostEvent(c condition, kind, msg string, at time.Time) release.Event {
	return release.Event{ID: fmt.Sprintf("host-%s-%s-%d", kind, c.key, at.UnixNano()), Service: "host", Kind: kind, Subject: c.subject,
		Message: msg, At: at.UTC()}
}

// spell says how long a reading has been bad; upkeep messages are sentences.
func spell(c condition, d time.Duration) string {
	if c.hold != 0 || c.kind == KindInodesLow {
		return ""
	}
	return fmt.Sprintf(" for %s", d.Round(time.Minute))
}

func resolved(c condition) string {
	switch c.kind {
	case KindRebootNeeded:
		return "no restart of the server is needed any more"
	case KindSecurityUpdates:
		return "the operating system's security updates are installed"
	case KindUnitFailed:
		return "no systemd unit is failed any more"
	case KindClockUnsynced:
		return "the server's clock is synchronised again"
	case KindDiskFilling:
		return "the disk is no longer filling up fast"
	case KindInodesLow:
		return "there is room for new files again"
	}
	return "resolved: " + c.msg
}

func gbs(b uint64) string { return fmt.Sprintf("%.1f GB", float64(b)/float64(1<<30)) }
