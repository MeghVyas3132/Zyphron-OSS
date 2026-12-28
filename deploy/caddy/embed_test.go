package caddy

import (
	"os/exec"
	"strings"
	"testing"
)

// The workflows publish the image under the tag the servers ask for. A patch
// that is added to the directory but not to embed.go fails here.
func TestTagMatchesTheScript(t *testing.T) {
	out, err := exec.Command("bash", "../../scripts/caddy-tag.sh").Output()
	if err != nil {
		t.Skip("no bash or openssl:", err)
	}
	if got := strings.TrimSpace(string(out)); got != Tag() {
		t.Fatalf("the script says %s, the binary %s", got, Tag())
	}
}
