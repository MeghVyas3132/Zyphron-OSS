// Package notify emails release decisions and incidents to the owner. Every
// event is in the activity feed (the events table); only state changes email.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// KindEmailFailed is the feed event recorded when an email could not be sent.
const KindEmailFailed = "notify.email_failed"

// DefaultKinds are the events that email (spec §7.11); "x.*" matches a prefix.
var DefaultKinds = []string{release.KindPromoted, release.KindRolledBack, release.KindFailed, "incident.*", "domain.unrouted", "resource.raised", "host.*", "cert.*", "cron.*", "backup.*", "restore.*", "reboot.*", "update.*", "care.gave_up", "release.held", "report.weekly"}

// Message is one email. ID, when set, identifies it across retries (the
// event's id): a mailer that supports it sends it at most once.
type Message struct {
	ID      string
	From    string
	To      []string
	Subject string
	Text    string
}

// ErrPermanent marks a send error that a retry cannot fix (a rejected sender
// or recipient, a bad key): such an email is not retried.
var ErrPermanent = errors.New("permanent")

// Permanent marks err as one a retry cannot fix.
func Permanent(err error) error { return fmt.Errorf("%w (%w)", err, ErrPermanent) }

// Mailer sends email.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// Feed records events in the activity feed.
type Feed interface {
	RecordEvents(ctx context.Context, evs []release.Event) ([]release.Event, error)
}

// Notifier emails the events that change a release's or an incident's state,
// retrying with backoff; a delivery that never succeeds is recorded in the feed.
type Notifier struct {
	Mailer Mailer
	From   string
	To     []string
	// Dest, when set, is asked for the three above with every email: settings
	// that change while it runs. A nil Mailer means nobody is emailed.
	Dest     func(ctx context.Context) (Mailer, string, []string)
	Kinds    []string                                                                    // nil: DefaultKinds
	Feed     Feed                                                                        // optional
	Timeline func(ctx context.Context, service, release string) ([]release.Event, error) // optional
	Backoff  []time.Duration                                                             // waits between attempts (default 10s, 1m, 5m, 30m)
	Log      *slog.Logger

	queue chan release.Event
	once  sync.Once
}

func (n *Notifier) init() {
	n.once.Do(func() {
		n.queue = make(chan release.Event, 1000)
		if n.Log == nil {
			n.Log = slog.New(slog.DiscardHandler)
		}
	})
}

// Emails reports whether events of kind send an email.
func (n *Notifier) Emails(kind string) bool {
	kinds := n.Kinds
	if kinds == nil {
		kinds = DefaultKinds
	}
	for _, k := range kinds {
		if k == kind || strings.HasSuffix(k, ".*") && strings.HasPrefix(kind, strings.TrimSuffix(k, "*")) {
			return true
		}
	}
	return false
}

// Notify queues the events that email; it never blocks. Call it only with
// events stored for the first time, so a retried delivery does not email twice.
func (n *Notifier) Notify(evs []release.Event) {
	if n == nil || n.Dest == nil && (n.Mailer == nil || len(n.To) == 0) {
		return
	}
	n.init()
	for _, e := range evs {
		if !n.Emails(e.Kind) || e.Notified {
			continue
		}
		select {
		case n.queue <- e:
		default:
			n.Log.Error("email queue full; event only in the feed", "event", e.ID)
		}
	}
}

// Run delivers queued emails until ctx ends. Start it before Notify is called.
func (n *Notifier) Run(ctx context.Context) {
	if n == nil {
		return
	}
	n.init()
	// One worker per service with emails waiting: a stuck email (retries
	// against a slow server) holds up only its own service's, which stay in order.
	var (
		mu      sync.Mutex
		pending = map[string][]release.Event{}
		wg      sync.WaitGroup
	)
	defer func() {
		wg.Wait()
		for {
			select {
			case e := <-n.queue:
				n.unsent(ctx, e, errStopped)
			default:
				return
			}
		}
	}()
	work := func(service string) {
		defer wg.Done()
		for {
			mu.Lock()
			q := pending[service]
			if len(q) == 0 || ctx.Err() != nil {
				delete(pending, service)
				mu.Unlock()
				for _, e := range q {
					n.unsent(ctx, e, errStopped)
				}
				return
			}
			e := q[0]
			pending[service] = q[1:]
			mu.Unlock()
			n.deliver(ctx, e)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-n.queue:
			mu.Lock()
			q, busy := pending[e.Service]
			var drop *release.Event
			if len(q) >= maxWaiting { // the mail server has refused for long: the newest matter most
				drop, q = &q[0], q[1:]
			}
			pending[e.Service] = append(q, e)
			mu.Unlock()
			if drop != nil {
				n.unsent(ctx, *drop, errors.New("too many emails were waiting"))
			}
			if !busy {
				wg.Add(1)
				go work(e.Service)
			}
		}
	}
}

// Send emails e once, now (no queue, no retries): for the agent, which has no
// feed to record a failure in and hands the event to the server instead.
func (n *Notifier) Send(ctx context.Context, e release.Event) error {
	m := Render(e, nil)
	m.ID, m.From, m.To = e.ID, n.From, n.To
	return n.Mailer.Send(ctx, m)
}

func (n *Notifier) dest(ctx context.Context) (Mailer, string, []string) {
	if n.Dest != nil {
		return n.Dest(ctx)
	}
	return n.Mailer, n.From, n.To
}

func (n *Notifier) deliver(ctx context.Context, e release.Event) {
	if m, _, _ := n.dest(ctx); m == nil {
		return
	}
	var timeline []release.Event
	if n.Timeline != nil && e.Release != "" {
		var err error
		if timeline, err = n.Timeline(ctx, e.Service, e.Release); err != nil {
			n.Log.Warn("timeline for email", "event", e.ID, "err", err)
		}
	}
	m := Render(e, timeline)
	m.ID = e.ID
	backoff := n.Backoff
	if backoff == nil {
		backoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute}
	}
	var err error
	for attempt := 0; ; attempt++ {
		var mailer Mailer
		if mailer, m.From, m.To = n.dest(ctx); mailer == nil {
			return // removed meanwhile
		}
		sendCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err = mailer.Send(sendCtx, m)
		cancel()
		if err == nil {
			return
		}
		if attempt >= len(backoff) || ctx.Err() != nil || errors.Is(err, ErrPermanent) {
			break
		}
		n.Log.Warn("email not sent; retrying", "event", e.ID, "attempt", attempt+1, "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(backoff[attempt]):
		}
	}
	n.unsent(ctx, e, err)
}

var errStopped = errors.New("the server stopped before it could be sent")

// maxWaiting bounds the emails that wait for one service.
const maxWaiting = 100

// unsent puts down in the feed that nobody was told of e.
func (n *Notifier) unsent(ctx context.Context, e release.Event, err error) {
	n.Log.Error("email not sent", "event", e.ID, "err", err)
	if n.Feed != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		f := release.Event{ID: e.ID + "-email-failed", Service: e.Service, Release: e.Release, Kind: KindEmailFailed,
			Message: fmt.Sprintf("email about %s was not sent: %v", e.Kind, err), At: time.Now()}
		if _, ferr := n.Feed.RecordEvents(ctx, []release.Event{f}); ferr != nil {
			n.Log.Error("record email failure", "err", ferr)
		}
	}
}

// Render writes the email for e: the subject names the service and the
// decision, the body gives the reason, the numbers and the release's timeline.
func Render(e release.Event, timeline []release.Event) Message {
	what := map[string]string{
		release.KindPromoted:        "release %s promoted",
		release.KindRolledBack:      "release %s rolled back",
		release.KindFailed:          "release %s failed",
		release.KindStableUnhealthy: "incident: stable has no healthy replica during release %s",
	}[e.Kind]
	var headline string
	if what != "" {
		headline = fmt.Sprintf(what, e.Release)
	} else {
		headline = strings.ReplaceAll(e.Kind, "_", " ")
		if e.Release != "" {
			headline += " (" + e.Release + ")"
		}
	}
	subject := "[Zyphron] " + e.Service + ": " + headline
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n\n", e.Service, headline)
	if e.Message != "" {
		fmt.Fprintf(&b, "%s\n\n", e.Message)
	}
	if len(e.Numbers) > 0 {
		b.WriteString("Numbers\n")
		for _, k := range slices.Sorted(maps.Keys(e.Numbers)) {
			fmt.Fprintf(&b, "  %-24s %s\n", k, number(k, e.Numbers[k]))
		}
		b.WriteString("\n")
	}
	if len(timeline) > 0 {
		b.WriteString("Timeline (UTC)\n")
		for _, t := range timeline {
			fmt.Fprintf(&b, "  %s  %-26s %s\n", t.At.UTC().Format("15:04:05"), t.Kind, t.Message)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "At %s UTC.\n", e.At.UTC().Format("2006-01-02 15:04:05"))
	return Message{Subject: subject, Text: b.String()}
}

func number(key string, v float64) string {
	switch {
	case strings.HasSuffix(key, "_rate"):
		return fmt.Sprintf("%.2f%%", v*100)
	case strings.HasSuffix(key, "_ms"):
		return fmt.Sprintf("%.0f ms", v)
	case key == "weight":
		return fmt.Sprintf("%.0f%%", v)
	default:
		return fmt.Sprintf("%g", v)
	}
}
