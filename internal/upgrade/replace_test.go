package upgrade

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	edgehandover "github.com/MeghVyas3132/Zyphron-OSS/deploy/edge-handover"
)

// A host of files: caddy (the image it runs, "" when stopped), port (where its
// 443 is), copy (there: the traffic is on it), agent (there: it runs), fail
// (how often finish still fails), calls.
const fakeDocker = `#!/bin/bash
cd "$FAKE" || exit 1
case "$1 $2" in
"ps "*) [[ ! -s caddy ]] || echo zyphron-caddy-1 ;;
"image inspect") echo "id-${@: -1}" ;;
"inspect -f") echo "id-$(cat caddy)" ;;
"port "*) cat port ;;
"stop "*) echo "docker stop" >>calls; : >caddy ;;
esac
`

const fakeSystemctl = `#!/bin/bash
cd "$FAKE" || exit 1
echo "agent $1" >>calls
if [[ $1 == stop ]]; then rm -f agent; else
  touch agent
  [[ -s caddy ]] || sed -n 's/^ *image: *//p' system.yaml >caddy
fi
`

const fakeHandover = `#!/bin/bash
cd "$FAKE" || exit 1
[[ $1 == status ]] || echo "$1" >>calls
case $1 in
status) if [[ -e copy ]]; then echo "zyphron-caddy-handover has the traffic (6 rules)"; else echo "no handover in progress"; fi ;;
switch) touch copy ;;
finish)
  n=$(cat fail)
  if ((n > 0)); then echo $((n - 1)) >fail; exit 1; fi
  if [[ -e refuse && $(cat caddy) == "$(cat refuse)" ]]; then exit 1; fi
  rm -f copy ;;
esac
`

func TestReplaceScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the script is for Linux")
	}
	const old, image = "x/zyphron-caddy:1", "x/zyphron-caddy:2"
	for name, c := range map[string]struct {
		set    map[string]string // files that differ
		ok     bool
		caddy  string // that runs in the end
		out    string // is said
		calls  string // in this order
		silent bool   // nothing but looking
		copied bool   // the copy keeps the traffic
	}{
		"replaced":              {ok: true, caddy: image, calls: "agent start,agent stop,switch,drain,agent stop,docker stop,agent start,finish"},
		"beside another edge":   {set: map[string]string{"port": "127.0.0.1:8444"}, caddy: old, out: "nothing changed", silent: true},
		"no port":               {set: map[string]string{"port": ""}, caddy: old, out: "nothing changed", silent: true},
		"a handover by hand":    {set: map[string]string{"copy": ""}, caddy: old, out: "by hand", silent: true, copied: true},
		"cut off after switch":  {set: map[string]string{"copy": "", "previous": old}, ok: true, caddy: image, calls: "agent stop,drain,agent stop,docker stop,agent start,finish"},
		"cut off before finish": {set: map[string]string{"copy": "", "previous": old, "caddy": image, "system.yaml": "    image: " + image + "\n"}, ok: true, caddy: image, calls: "finish"},
		"serves nothing":        {set: map[string]string{"refuse": image}, caddy: old, out: old + " runs again"},
		"a site was down":       {set: map[string]string{"fail": "4"}, caddy: old, out: old + " runs again", calls: "finish,finish,finish,finish,finish"},
		"never":                 {set: map[string]string{"fail": "999999"}, caddy: old, out: "update-host edge", copied: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			files := map[string]string{"caddy": old, "port": "0.0.0.0:443\n[::]:443\n", "fail": "0", "agent": "", "calls": "",
				"system.yaml": "containers:\n  - service: zyphron-caddy\n    image: " + old + "\n"}
			for f, body := range c.set {
				files[f] = body
			}
			for f, body := range map[string]string{"docker": fakeDocker, "systemctl": fakeSystemctl, "handover.sh": fakeHandover,
				"replace.sh": string(edgehandover.Replace), "iptables": "#!/bin/sh\n", "curl": "#!/bin/sh\n"} {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o700); err != nil { //nolint:gosec // it is run
					t.Fatal(err)
				}
			}
			for f, body := range files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(dir, "replace.sh"), image) //nolint:gosec // our own script
			cmd.Env = append(os.Environ(), "FAKE="+dir, "PATH="+dir+":"+os.Getenv("PATH"), "SYSTEM="+filepath.Join(dir, "system.yaml"),
				"WAIT=2", "RETRY=2", "PAUSE=0.2")
			out, err := cmd.CombinedOutput()
			read := func(f string) string {
				b, _ := os.ReadFile(filepath.Join(dir, f)) //nolint:gosec // the test's own
				return strings.TrimSpace(string(b))
			}
			there := func(f string) bool { _, err := os.Stat(filepath.Join(dir, f)); return err == nil }
			calls := strings.ReplaceAll(read("calls"), "\n", ",")
			if (err == nil) != c.ok || !strings.Contains(string(out), c.out) || read("caddy") != c.caddy || there("copy") != c.copied {
				t.Fatalf("%v, Caddy %q, copy %v, %s\n%s", err, read("caddy"), there("copy"), calls, out)
			}
			if c.silent && (strings.Contains(calls, "stop") || strings.Contains(calls, "switch") || strings.Contains(calls, "drain") || strings.Contains(calls, "finish")) {
				t.Fatal("not left alone:", calls)
			}
			if !strings.Contains(calls, c.calls) && !inOrder(calls, c.calls) {
				t.Fatalf("calls %s, want %s", calls, c.calls)
			}
			if !there("agent") {
				t.Fatal("the agent was left stopped")
			}
			if there("previous") != (name == "never") {
				t.Fatal("previous:", there("previous"))
			}
		})
	}
}

// inOrder: every word of want is in calls, one after the other.
func inOrder(calls, want string) bool {
	for w := range strings.SplitSeq(want, ",") {
		_, rest, ok := strings.Cut(calls, w)
		if !ok {
			return false
		}
		calls = rest
	}
	return true
}
