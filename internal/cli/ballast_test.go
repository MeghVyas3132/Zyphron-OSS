package cli

import "testing"

// The ballast touches every page it holds, so the memory is really used (an
// untouched allocation costs the host nothing).
func TestHoldMemoryTouchesEveryPage(t *testing.T) {
	b := holdMemory(10 << 20)
	if len(b) != 10<<20 {
		t.Fatalf("held %d bytes", len(b))
	}
	for i := 0; i < len(b); i += 4096 {
		if b[i] == 0 {
			t.Fatalf("page at %d not touched", i)
		}
	}
	if _, err := run(t, "ballast", "lots"); err == nil {
		t.Fatal("a size that is not a number accepted")
	}
}
