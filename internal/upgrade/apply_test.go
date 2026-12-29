package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPreReleasesAreOrdered(t *testing.T) {
	order := []string{"0.2.9", "0.3.0-beta.2", "0.3.0-main.9", "0.3.0-main.10", "0.3.0-rc.1", "0.3.0-rc.1.1", "0.3.0", "0.3.1-main.1"}
	for i, a := range order {
		for j, b := range order {
			if Older(a, b) != (i < j) {
				t.Errorf("Older(%s, %s) = %v", a, b, i >= j)
			}
		}
	}
}

func TestLatest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/m/channels.json" {
			_, _ = w.Write([]byte(`{"stable":"v0.3.0","main":"0.3.1-main.7"}`))
			return
		}
		_, _ = w.Write([]byte(`[{"tag_name":"main-build","prerelease":true},{"tag_name":"v0.5.0","draft":true},{"tag_name":"v0.4.0-rc.1","prerelease":true},
			{"tag_name":"v0.2.9"},{"tag_name":"v0.3.0"}]`))
	}))
	defer srv.Close()
	gh := &Upgrader{BaseURL: DefaultBaseURL, API: srv.URL + "/list"}
	for channel, want := range map[string]string{Stable: "0.3.0", Beta: "0.4.0-rc.1"} {
		if b, err := gh.Latest(t.Context(), channel); err != nil || b.Version != want || b.Dir != "v"+want {
			t.Errorf("%s: %+v %v", channel, b, err)
		}
	}
	mirror := &Upgrader{BaseURL: srv.URL + "/m"}
	if b, err := mirror.Latest(t.Context(), Main); err != nil || b != (Build{Version: "0.3.1-main.7", Dir: mainDir}) {
		t.Error(b, err)
	}
	if _, err := mirror.Latest(t.Context(), Beta); err == nil {
		t.Error("a channel without a build has one")
	}
}

// machine is a host whose services run whatever binary was there at the last
// restart.
type machine struct {
	binary  string
	runs    string
	broken  string // a version that starts but does not work
	untried string // a version that does not even start beside the other
	calls   int
	dieAt   int // the call during which the updater is killed
	backups []string
}

type killed struct{}

func (m *machine) step() {
	if m.calls++; m.calls == m.dieAt {
		panic(killed{})
	}
}

func (m *machine) Backup(_ context.Context, v string) error {
	m.step()
	m.backups = append(m.backups, v)
	return nil
}

func (m *machine) Try(_ context.Context, path, v string) error {
	m.step()
	if b, _ := os.ReadFile(path); string(b) != v {
		return fmt.Errorf("tried %q", b)
	}
	if v == m.untried {
		return errors.New("exit status 1")
	}
	return nil
}

func (m *machine) Idle(context.Context) error {
	m.step()
	return nil
}

func (m *machine) Restart(context.Context) error {
	m.step()
	b, err := os.ReadFile(m.binary)
	m.runs = string(b)
	return err
}

func (m *machine) Proven(_ context.Context, v string) error {
	m.step()
	if m.runs != v || v == m.broken {
		return fmt.Errorf("runs %s, not a working %s", m.runs, v)
	}
	return nil
}

func rel(t *testing.T, version, content string) *httptest.Server {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "zyphron", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(content))
	_ = tw.Close()
	_ = gz.Close()
	name := "zyphron_" + version + "_linux_arm64.tar.gz"
	sum := sha256.Sum256(buf.Bytes())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), name)
		case name:
			_, _ = w.Write(buf.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T) (*Updater, *machine) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", "zyphron")
	if err := errors.Join(os.Mkdir(filepath.Dir(bin), 0o700), os.WriteFile(bin, []byte("0.3.0"), 0o600)); err != nil {
		t.Fatal(err)
	}
	m := &machine{binary: bin, runs: "0.3.0"}
	return &Updater{Upgrader: &Upgrader{BaseURL: rel(t, "0.4.0", "0.4.0").URL, Binary: bin, OS: "linux", Arch: "arm64", Current: "0.3.0"},
		Host: m, Dir: filepath.Join(dir, "state"), Patience: time.Minute, Log: slog.New(slog.DiscardHandler)}, m
}

var next = Build{Version: "0.4.0", Dir: "v0.4.0"}

func state(t *testing.T, u *Updater, m *machine) (installed, runs, step string) {
	t.Helper()
	b, err := os.ReadFile(m.binary)
	if err != nil {
		t.Fatal("no binary: ", err)
	}
	j, err := ReadJournal(u.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), m.runs, j.Step
}

func TestUpdate(t *testing.T) {
	for _, c := range []struct{ name, broken, untried, want, step string }{
		{"good", "", "", "0.4.0", StepDone},
		{"does not work", "0.4.0", "", "0.3.0", StepFailed},
		{"does not start", "", "0.4.0", "0.3.0", StepFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, m := setup(t)
			m.broken, m.untried = c.broken, c.untried
			if err := u.Run(t.Context(), next); (err == nil) != (c.step == StepDone) {
				t.Fatal(err)
			}
			if installed, runs, step := state(t, u, m); installed != c.want || runs != c.want || step != c.step {
				t.Fatal(installed, runs, step)
			}
			if len(m.backups) != 1 {
				t.Fatal("no backup")
			}
		})
	}
}

// Killed in any step, on the way forward or back, the next run ends with one
// whole version that works.
func TestAnUpdateThatIsCutOff(t *testing.T) {
	for _, broken := range []string{"", "0.4.0"} {
		for die := 1; ; die++ {
			u, m := setup(t)
			m.broken, m.dieAt = broken, die
			died := func() (died bool) {
				defer func() {
					if r := recover(); r != nil {
						died = true
					}
				}()
				_ = u.Run(t.Context(), next)
				return false
			}()
			if !died {
				if die < 4 {
					t.Fatal("never cut off")
				}
				break
			}
			_ = u.Run(t.Context(), Build{})
			installed, runs, step := state(t, u, m)
			ok := installed == runs && installed != broken && (step == StepDone && runs == "0.4.0" || step == StepFailed && runs == "0.3.0")
			if !ok {
				t.Errorf("broken %q, killed in call %d: installed %s, runs %s, %s", broken, die, installed, runs, step)
			}
			if err := u.Run(t.Context(), Build{}); err != nil {
				t.Error("not over:", err)
			}
		}
	}
}

func TestAnEmptyRequestIsNone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "request.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := Request(dir); err != nil || b != (Build{}) {
		t.Fatal(b, err)
	}
}

// Cut off while the result was written, by a version that removed its files
// first: there is nothing left to put in place, and nothing to do.
func TestAnUpdateWithoutItsFilesIsOver(t *testing.T) {
	for step, want := range map[string]string{StepCheck: StepDone, StepBack: StepFailed} {
		u, m := setup(t)
		if err := (Journal{Build: next, From: "0.3.0", Step: step, Why: "why"}).write(u.Dir); err != nil {
			t.Fatal(err)
		}
		_ = u.Run(t.Context(), Build{})
		if j, err := ReadJournal(u.Dir); err != nil || j.Step != want || m.calls != 0 {
			t.Errorf("%s: %+v %v", step, j, err)
		}
	}
}

// The result is on disk before the files go.
func TestTheResultIsWrittenFirst(t *testing.T) {
	u, _ := setup(t)
	if err := os.MkdirAll(filepath.Join(u.Dir, "update.json"), 0o700); err != nil { // cannot be written
		t.Fatal(err)
	}
	if err := os.WriteFile(u.old(), []byte("0.3.0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := u.end(Journal{}, StepDone, nil); err == nil || gone(u.old()) {
		t.Fatal("the way back is gone, and nothing says the update is over:", err)
	}
}

// A server that cannot be restarted is not restarted for ever either.
func TestTheWayBackEnds(t *testing.T) {
	u, m := setup(t)
	m.broken = "0.4.0"
	u.Host = &noRestart{machine: m}
	runs := 0
	for err := u.Run(t.Context(), next); err != nil && runs < 10; err = u.Run(t.Context(), Build{}) {
		runs++
	}
	if installed, _, step := state(t, u, m); installed != "0.3.0" || step != StepFailed || runs != backTries {
		t.Fatal(installed, step, runs)
	}
}

type noRestart struct{ *machine }

func (*noRestart) Restart(context.Context) error { return errors.New("systemd is away") }
