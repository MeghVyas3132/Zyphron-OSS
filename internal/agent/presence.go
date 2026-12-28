package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// KindServerOff is the time the whole machine was away: a reboot, a crash, a
// power cut. Nobody on it can say so meanwhile, so it is told afterwards.
const KindServerOff = "incident.server_off"

const presenceEvery = 30 * time.Second

// Presence keeps a sign of life on disk. After a boot it says how long the
// machine was gone, or uptime would count that time as fine.
type Presence struct {
	Path    string
	Planned func() bool // the owner asked for this restart
	Now     func() time.Time
	BootID  func() string
	Log     *slog.Logger

	begun bool
	last  presence
}

type presence struct {
	Boot string    `json:"boot"`
	At   time.Time `json:"at"`
}

// Tick notes that the machine runs. The first one after a boot returns the time
// it did not.
func (p *Presence) Tick() []release.Event {
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.BootID == nil {
		p.BootID = BootID
	}
	now, boot := p.Now().UTC(), p.BootID()
	if boot == "" {
		return nil // nothing would tell a boot from a restart of the agent
	}
	var out []release.Event
	if !p.begun {
		p.begun = true
		if err := loadJSON(p.Path, &p.last); err != nil {
			p.warn("the last sign of life is unreadable", err)
			p.last = presence{}
		}
		if p.last.Boot != "" && p.last.Boot != boot && now.After(p.last.At) {
			out = p.away(p.last.At, now, boot)
		}
	} else if now.Sub(p.last.At) < presenceEvery && !now.Before(p.last.At) {
		return nil
	}
	p.last = presence{Boot: boot, At: now}
	if err := writeSynced(p.Path, p.last); err != nil {
		p.warn("write a sign of life", err)
	}
	return out
}

func (p *Presence) away(from, to time.Time, boot string) []release.Event {
	planned := p.Planned != nil && p.Planned()
	why := "Nobody planned that: its provider or its own log (journalctl -b -1) may say why"
	if planned {
		why = "That was the planned restart"
	}
	gone := to.Sub(from).Round(time.Second)
	// One email, at the end, and none for a restart the owner asked for.
	return []release.Event{
		{ID: "server-off-" + boot, Service: "host", Kind: KindServerOff, At: from, Notified: true,
			Message: fmt.Sprintf("the whole server was off for about %s. %s", gone, why)},
		{ID: "server-off-" + boot + "-over", Service: "host", Kind: KindServerOff + ".resolved", At: to, Notified: planned,
			Message: fmt.Sprintf("the server is back after about %s. %s", gone, why)},
	}
}

func (p *Presence) warn(msg string, err error) {
	if p.Log != nil {
		p.Log.Warn(msg, "err", err)
	}
}

// writeSynced is saveJSON for what a power cut must not empty.
func writeSynced(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // the agent's own state
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	for _, err := range []error{werr, serr, cerr} {
		if err != nil {
			return err
		}
	}
	return os.Rename(tmp, path)
}
