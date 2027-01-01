package runtime

import (
	"context"
	"strings"
	"testing"
)

// What a volume without a name holds would be deleted with its container.
func TestStartFailuresNeverDeletesData(t *testing.T) {
	for mount, kept := range map[string]bool{strings.Repeat("a1", 32) + ":/data": true, "shop_data:/data": false} {
		f := NewFake()
		f.AddImage("shop:1")
		id := f.AddInspected(Inspected{Name: "shop", Image: "shop:1", Mounts: []string{mount}})
		f.BreakContainer(id)
		var s StartFailures
		for range 2 * startTries {
			if _, err := s.Start(context.Background(), f, Observed{ID: id, Name: "shop", Image: "shop:1"}); err == nil {
				t.Fatal("a failed start reported as done")
			}
		}
		if _, ok := f.Get(id); ok != kept {
			t.Errorf("%s: kept = %v", mount, ok)
		}
	}
}
