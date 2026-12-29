// Package watch is the outside-in watcher (zyphron watch): it runs on another
// machine, probes the sites Zyphron serves, sends heartbeats to the server,
// and emails the owner itself when the server cannot be reached.
package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
)

// Probe is one target's state as the watcher judges it: down after two failed
// probes in a row.
type Probe struct {
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"` // the last answer (0: no answer)
	MS     int64  `json:"ms"`
	Error  string `json:"error,omitempty"`

	again bool // it failed twice in this round
}

// Heartbeat is what the watcher sends the server every round.
type Heartbeat struct {
	Probes []Probe `json:"probes"`
	// Emailed is, after the server was unreachable, the state of each site the
	// watcher emailed meanwhile: the server records those changes without
	// emailing them again.
	Emailed map[string]bool `json:"emailed,omitempty"`
}

// Watcher probes Zyphron's sites from outside.
type Watcher struct {
	Server string // the server's public URL
	Token  string // a watch token: heartbeats and targets, nothing else
	Cache  string // targets file, so probing goes on while the server is down
	HTTP   *http.Client
	Mailer notify.Mailer
	From   string
	To     []string
	Log    *slog.Logger
	// Pause: a site that fails at the first look after a start is asked again
	// after it, before anything is said. The server may know that it is down.
	Pause time.Duration

	looked      bool
	targets     []string
	fails       map[string]int
	states      map[string]Probe
	serverFails int
	serverDown  bool
	// serverKnows is each target's state in the last heartbeat the server got;
	// told is what the owner has been emailed since the server went down.
	serverKnows map[string]bool
	told        map[string]bool
	emailed     map[string]bool // those of told that an email really said
	saidDown    bool            // the owner knows that the server is unreachable
}

// Run does a round every minute until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	if w.Pause == 0 {
		w.Pause = 10 * time.Second
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// States is the latest judgement of every target.
func (w *Watcher) States() []Probe {
	out := make([]Probe, 0, len(w.states))
	for _, u := range w.targets {
		if p, ok := w.states[u]; ok {
			out = append(out, p)
		}
	}
	return out
}

// Tick does one round: targets, probes, heartbeat, emails.
func (w *Watcher) Tick(ctx context.Context) {
	if w.fails == nil {
		w.fails, w.states = map[string]int{}, map[string]Probe{}
	}
	w.loadTargets(ctx)
	probes := w.probeAll(ctx)
	for i, p := range probes {
		u := p.URL
		if p.OK {
			w.fails[u] = 0
		} else {
			w.fails[u]++
			if p.again {
				w.fails[u]++
			}
		}
		p.OK = w.fails[u] < 2
		w.states[u] = p
		probes[i] = p
	}
	hb := Heartbeat{Probes: probes}
	if w.serverDown {
		hb.Emailed = w.emailed
	}
	knew := w.serverKnows
	if err := w.call(ctx, http.MethodPost, "/v1/watch/heartbeat", hb, nil); err != nil {
		w.serverFails++
		w.logf("heartbeat", err)
	} else {
		w.serverFails = 0
		w.serverKnows = map[string]bool{}
		for _, p := range probes {
			w.serverKnows[p.URL] = p.OK
		}
	}
	switch {
	case w.serverFails >= 2 && !w.serverDown:
		w.serverDown = true
		w.saidDown = false
	case w.serverFails == 0 && w.serverDown:
		w.serverDown = false
		if w.saidDown {
			w.mail(ctx, "Zyphron server reachable again", w.Server+" answers the watcher again.")
		}
		// It hears of a change only when it differs from what it knew before.
		for _, p := range probes {
			if said, ok := w.emailed[p.URL]; ok && said != p.OK && knew[p.URL] == p.OK {
				w.mailSite(ctx, p, "")
			}
		}
	}
	if w.serverDown && !w.saidDown && (w.mails() || w.serverFails == 2) {
		w.saidDown = w.mail(ctx, "Zyphron server unreachable", fmt.Sprintf("The watcher could not reach %s twice in a row. "+
			"Sites are still probed from here; you will get an email when one goes down or comes back, and when the server is reachable again.", w.Server))
	}
	if !w.serverDown { // the server raises (and emails) incident.site_down itself
		w.told, w.emailed = nil, nil
		return
	}
	// The server is down: email every change it has not heard of, including
	// ones from the rounds whose heartbeats were already lost.
	if w.told == nil {
		w.emailed = map[string]bool{}
		w.told = maps.Clone(w.serverKnows)
		if w.told == nil {
			w.told = map[string]bool{}
		}
	}
	for _, p := range probes {
		was, seen := w.told[p.URL]
		if (seen && was == p.OK) || (!seen && p.OK) {
			continue
		}
		switch {
		case w.mailSite(ctx, p, " The Zyphron server is unreachable too."):
			w.told[p.URL], w.emailed[p.URL] = p.OK, p.OK
		case !w.mails(): // the log has it
			w.told[p.URL] = p.OK
		} // or again in the next round
	}
}

func (w *Watcher) mailSite(ctx context.Context, p Probe, more string) bool {
	state, detail := "down", fmt.Sprintf("last answer: %d %s", p.Status, p.Error)
	if p.OK {
		state, detail = "back up", fmt.Sprintf("answered %d in %d ms", p.Status, p.MS)
	}
	return w.mail(ctx, fmt.Sprintf("%s is %s", p.URL, state), fmt.Sprintf("%s is %s (%s).%s", p.URL, state, detail, more))
}

// probeAll asks every target, a few at a time: sites that hang must not make
// the heartbeat late.
func (w *Watcher) probeAll(ctx context.Context) []Probe {
	out := make([]Probe, len(w.targets))
	first := !w.looked && len(w.targets) > 0
	w.looked = w.looked || first
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for i, u := range w.targets {
		wg.Go(func() {
			slots <- struct{}{}
			out[i] = w.probe(ctx, u)
			<-slots
			if first && !out[i].OK && w.Pause > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(w.Pause):
				}
				if out[i] = w.probe(ctx, u); !out[i].OK {
					out[i].again = true
				}
			}
		})
	}
	wg.Wait()
	return out
}

func (w *Watcher) loadTargets(ctx context.Context) {
	var t []string
	if err := w.call(ctx, http.MethodGet, "/v1/watch/targets", nil, &t); err == nil {
		w.targets = t
		if b, err := json.Marshal(t); err == nil && w.Cache != "" {
			_ = os.MkdirAll(filepath.Dir(w.Cache), 0o750)
			_ = os.WriteFile(w.Cache, b, 0o600)
		}
		return
	}
	if w.targets != nil || w.Cache == "" {
		return
	}
	if b, err := os.ReadFile(w.Cache); err == nil {
		_ = json.Unmarshal(b, &w.targets)
	}
}

func (w *Watcher) probe(ctx context.Context, url string) Probe {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p := Probe{URL: url}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = w.client().Do(req); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			p.Status = resp.StatusCode
		}
	}
	p.MS = time.Since(start).Milliseconds()
	if err != nil {
		p.Error = err.Error()
	}
	p.OK = err == nil && p.Status < 500
	return p
}

func (w *Watcher) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(w.Server, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	return nil
}

func (w *Watcher) client() *http.Client {
	if w.HTTP != nil {
		return w.HTTP
	}
	// A new connection each time, as a visitor makes one: over an open one,
	// a site whose address, certificate or port is gone still answers.
	return &http.Client{Timeout: 15 * time.Second, Transport: fresh, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // a redirect is an answer
	}}
}

var fresh = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	return t
}()

func (w *Watcher) mails() bool { return w.Mailer != nil && len(w.To) > 0 }

// mail reports whether the owner was told.
func (w *Watcher) mail(ctx context.Context, subject, text string) bool {
	if !w.mails() {
		w.logf(subject, nil)
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m := notify.Message{From: w.From, To: slices.Clone(w.To), Subject: "[Zyphron watch] " + subject, Text: text}
	if err := w.Mailer.Send(ctx, m); err != nil {
		w.logf("email "+subject, err)
		return false
	}
	return true
}

func (w *Watcher) logf(what string, err error) {
	if w.Log == nil {
		return
	}
	if err != nil {
		w.Log.Warn(what, "err", err)
		return
	}
	w.Log.Info(what)
}
