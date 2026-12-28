package runtime

import (
	"strings"
	"testing"
	"time"
)

func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{each: func(at time.Time, b []byte) { got = append(got, at.Format("05.000")+" "+string(b)) }}
	long := strings.Repeat("x", 10_000)
	for _, p := range []string{"2026-12-28T10:00:01.5Z hel", "lo\r\n2026-12-28T10:00:02Z \n\nnonsense\n2026-12-28T10:00:03Z " + long + "\n2026-12-28T10:0", "0:04Z unfinished"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
	}
	w.end()
	if len(got) != 4 || got[0] != "01.500 hello" || got[1] != "02.000 " || len(got[2]) != 7+maxLine || got[3] != "04.000 unfinished" {
		t.Fatalf("%.60q", got)
	}
}
