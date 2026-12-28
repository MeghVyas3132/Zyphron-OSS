package plan

import (
	"testing"
	"time"
)

func TestPercentileFromAHistogram(t *testing.T) {
	if Percentile(nil, 0.95) != 0 {
		t.Fatal("an empty histogram has a percentile")
	}
	var h [LatencyBuckets]int
	for ms := 1; ms <= 1000; ms++ { // evenly 1 ms to 1 s
		h[LatencyBucket(time.Duration(ms)*time.Millisecond)]++
	}
	for q, want := range map[float64]float64{0.5: 500, 0.95: 950, 0.99: 990} {
		got := float64(Percentile(h[:], q)) / 1e6
		if got < want*0.8 || got > want*1.2 {
			t.Errorf("p%.0f = %.0f ms, want about %.0f", q*100, got, want)
		}
	}
	if b := LatencyBucket(time.Hour); b != LatencyBuckets-1 {
		t.Errorf("an hour is in bucket %d", b)
	}
	if b := LatencyBucket(-time.Second); b != 0 {
		t.Errorf("a clock set back: bucket %d", b)
	}
	for _, s := range []string{"", "x", "s/", "c/", "host/x"} {
		if ValidSubject(s) {
			t.Errorf("%q is taken for a subject", s)
		}
	}
}
