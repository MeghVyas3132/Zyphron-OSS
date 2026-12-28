// Package usage measures what the machine and every container on it use, from
// the kernel's own counters (cgroup v2 and /proc): no extra process, and Docker
// is only asked which containers run.
package usage

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
)

// counters are a container's or the host's totals since it started.
type counters struct {
	cpu       float64 // seconds
	throttled float64
	mem       int64
	memLimit  int64
	rx, tx    int64
	rd, wr    int64
	oom       int64
	dir       os.FileInfo // the cgroup: another one means the container was started again
}

type fsys struct{ root string }

func (f fsys) path(p string) string { return filepath.Join("/", f.root, p) }

func (f fsys) read(p string) []byte {
	b, _ := os.ReadFile(f.path(p)) //nolint:gosec // fixed kernel paths
	return b
}

// fields reads "name value" lines.
func fields(b []byte) map[string]int64 {
	out := map[string]int64{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); ok && err == nil {
			out[k] = n
		}
	}
	return out
}

// cgroups are where Docker puts container id: with systemd's cgroup driver, the
// default, and without.
func cgroups(id string) []string {
	return []string{"sys/fs/cgroup/system.slice/docker-" + id + ".scope", "sys/fs/cgroup/docker/" + id}
}

// container reads container id's counters; ok is false when it does not run.
func (f fsys) container(id string) (c counters, ok bool) {
	for _, dir := range cgroups(id) {
		info, err := os.Stat(f.path(dir))
		if err != nil {
			continue
		}
		cpu := fields(f.read(dir + "/cpu.stat"))
		if _, has := cpu["usage_usec"]; !has {
			return c, false
		}
		c = counters{cpu: float64(cpu["usage_usec"]) / 1e6, throttled: float64(cpu["throttled_usec"]) / 1e6, dir: info,
			oom: fields(f.read(dir + "/memory.events"))["oom_kill"]}
		cur, _ := strconv.ParseInt(strings.TrimSpace(string(f.read(dir+"/memory.current"))), 10, 64)
		c.mem = max(cur-fields(f.read(dir + "/memory.stat"))["inactive_file"], 0)
		c.memLimit, _ = strconv.ParseInt(strings.TrimSpace(string(f.read(dir+"/memory.max"))), 10, 64) // "max": 0
		c.rd, c.wr = diskIO(f.read(dir + "/io.stat"))
		if pid, _, _ := strings.Cut(string(f.read(dir+"/cgroup.procs")), "\n"); pid != "" && !f.hostNetwork(pid) {
			c.rx, c.tx = netIO(f.read("proc/"+pid+"/net/dev"), func(string) bool { return true })
		}
		return c, true
	}
	return c, false
}

// hostNetwork: a container on the host's network would show the host's traffic.
func (f fsys) hostNetwork(pid string) bool {
	host, err := os.Readlink(f.path("proc/1/ns/net"))
	own, err2 := os.Readlink(f.path("proc/" + pid + "/ns/net"))
	return err == nil && err2 == nil && host == own
}

func (f fsys) host() (c counters, ok bool) {
	h := resources.ProcHost{Root: f.root}
	total, avail, err := h.Memory()
	if err != nil {
		return c, false
	}
	c.mem, c.memLimit = int64(total-min(avail, total)), int64(total) //nolint:gosec // bytes of memory
	first, _, _ := bytes.Cut(f.read("proc/stat"), []byte("\n"))
	// cpu user nice system idle iowait irq softirq steal ..., in hundredths.
	for i, v := range strings.Fields(string(first)) {
		if n, err := strconv.ParseFloat(v, 64); err == nil && i > 0 && i < 9 && i != 4 && i != 5 {
			c.cpu += n / 100
		}
	}
	c.rd, c.wr = diskIO(f.read("sys/fs/cgroup/io.stat"))
	c.rx, c.tx = netIO(f.read("proc/1/net/dev"), func(dev string) bool {
		for _, p := range []string{"veth", "docker", "br-", "virbr"} { // what containers say to each other
			if strings.HasPrefix(dev, p) {
				return false
			}
		}
		return true
	})
	return c, true
}

func diskIO(stat []byte) (rd, wr int64) {
	for _, f := range strings.Fields(string(stat)) {
		k, v, _ := strings.Cut(f, "=")
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "rbytes":
			rd += n
		case "wbytes":
			wr += n
		}
	}
	return rd, wr
}

func netIO(dev []byte, count func(string) bool) (rx, tx int64) {
	for _, line := range strings.Split(string(dev), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		f := strings.Fields(rest)
		if !ok || name == "lo" || len(f) < 9 || !count(name) {
			continue
		}
		r, _ := strconv.ParseInt(f[0], 10, 64)
		t, _ := strconv.ParseInt(f[8], 10, 64)
		rx, tx = rx+r, tx+t
	}
	return rx, tx
}
