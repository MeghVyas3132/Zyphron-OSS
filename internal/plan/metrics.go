package plan

import (
	"math"
	"strings"
	"time"
)

// Subjects a metric point can be about: the machine, a service (all its copies
// together, across releases), or any other container by name.
const (
	SubjectHost      = "host"
	subjectService   = "s/"
	subjectContainer = "c/"
)

// ServiceSubject is the subject of the service with id.
func ServiceSubject(id string) string { return subjectService + id }

// ContainerSubject is the subject of a container that is no service's copy.
func ContainerSubject(name string) string { return subjectContainer + name }

// ValidSubject reports whether s names a subject.
func ValidSubject(s string) bool {
	_, svc := strings.CutPrefix(s, subjectService)
	_, ctr := strings.CutPrefix(s, subjectContainer)
	return s == SubjectHost || (svc || ctr) && len(s) > 2 && len(s) <= 260 && !strings.ContainsRune(s, 0)
}

// MetricPoint is what one subject used and served in one minute (or, read back,
// in a longer step). Amounts are totals of the step, levels are averages.
type MetricPoint struct {
	At      time.Time `json:"at"` // start of the step
	Subject string    `json:"subject"`

	CPU       float64 `json:"cpu"`                 // cores in use
	CPUMax    float64 `json:"cpu_max"`             // highest 10 s
	Throttled float64 `json:"throttled,omitempty"` // seconds held back by the CPU limit
	Mem       int64   `json:"mem"`                 // bytes, without file cache the kernel can drop
	MemMax    int64   `json:"mem_max"`
	MemLimit  int64   `json:"mem_limit,omitempty"` // of one copy; the machine's total for the host
	NetRx     int64   `json:"net_rx,omitempty"`
	NetTx     int64   `json:"net_tx,omitempty"`
	DiskRead  int64   `json:"disk_read,omitempty"`
	DiskWrite int64   `json:"disk_write,omitempty"`

	Copies   int `json:"copies,omitempty"` // running containers, the most at once
	Restarts int `json:"restarts,omitempty"`
	OOM      int `json:"oom,omitempty"` // processes killed for want of memory

	Requests int   `json:"requests,omitempty"`
	Errors   int   `json:"errors,omitempty"` // 5xx answers
	Latency  []int `json:"latency,omitempty"`

	// The host's fullest disk, and how much of the time tasks waited for a CPU.
	DiskUsed  int64   `json:"disk_used,omitempty"`
	DiskTotal int64   `json:"disk_total,omitempty"`
	Pressure  float64 `json:"pressure,omitempty"`
}

// LatencyBuckets is how many buckets Latency has at most. Bucket 0 holds
// requests under 1 ms and each next one reaches a square root of two further,
// so histograms of any minutes and copies add up, and a percentile read from
// one is within a fifth of the truth. The last holds everything slower.
const LatencyBuckets = 34

// LatencyBucket is the bucket for a request that took d.
func LatencyBucket(d time.Duration) int {
	ms := float64(d) / float64(time.Millisecond)
	if ms < 1 {
		return 0
	}
	return min(1+int(2*math.Log2(ms)), LatencyBuckets-1)
}

func bucketFrom(i int) float64 { // in ms
	if i == 0 {
		return 0
	}
	return math.Pow(2, float64(i-1)/2)
}

// Percentile reads the q-th quantile (0 to 1) from a histogram; 0 when empty.
func Percentile(latency []int, q float64) time.Duration {
	total := 0
	for _, n := range latency {
		total += n
	}
	if total == 0 {
		return 0
	}
	rank := q * float64(total)
	seen := 0.0
	for i, n := range latency {
		if n > 0 && seen+float64(n) >= rank {
			from, to := bucketFrom(i), bucketFrom(i+1)
			return time.Duration((from + (to-from)*(rank-seen)/float64(n)) * float64(time.Millisecond))
		}
		seen += float64(n)
	}
	return time.Duration(bucketFrom(len(latency)) * float64(time.Millisecond))
}
