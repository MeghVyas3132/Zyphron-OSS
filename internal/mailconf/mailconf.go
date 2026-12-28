// Package mailconf keeps the email settings made in the dashboard: sealed in
// the server's database, and sealed on the agent's disk, so the agent can say
// that the server is down.
package mailconf

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/sealed"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

// Settings say how email is sent, and from and to whom.
type Settings struct {
	From      string   `json:"from"`
	To        []string `json:"to"`
	SMTPURL   string   `json:"smtp_url,omitempty"`   // smtp:// or smtps://, with user and password
	ResendKey string   `json:"resend_key,omitempty"` // instead of a mail server
	Rev       string   `json:"rev,omitempty"`        // changes with every change
	// ResendKeyFile is the settings file's way: read with every email.
	ResendKeyFile string `json:"-"`
}

// Form is what the owner fills in.
type Form struct {
	From      string `json:"from"`
	To        string `json:"to"`     // comma-separated
	Server    string `json:"server"` // host or host:port
	User      string `json:"user"`
	Password  string `json:"password"`
	ResendKey string `json:"resend_key"`
}

// Settings checks the form.
func (f Form) Settings() (Settings, error) {
	s := Settings{From: strings.TrimSpace(f.From), ResendKey: strings.TrimSpace(f.ResendKey)}
	from, err := mail.ParseAddress(s.From)
	if err != nil {
		return s, errors.New("the sender is no email address")
	}
	s.From = written(from)
	for _, t := range strings.Split(f.To, ",") {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		a, err := mail.ParseAddress(t)
		if err != nil {
			return s, fmt.Errorf("%q is no email address", t)
		}
		s.To = append(s.To, written(a))
	}
	if len(s.To) == 0 {
		return s, errors.New("say who gets the emails")
	}
	server := strings.TrimSpace(f.Server)
	switch {
	case (server == "") == (s.ResendKey == ""):
		return s, errors.New("give a mail server or a Resend key, one of the two")
	case server == "":
		return s, nil
	}
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		host, port = server, "465"
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil || host == "" || strings.ContainsAny(host, "/@ ") {
		return s, errors.New("write the mail server as smtp.example.com or smtp.example.com:587")
	}
	u := url.URL{Scheme: "smtp", Host: net.JoinHostPort(host, port)}
	if port == "465" {
		u.Scheme = "smtps"
	}
	if f.User != "" {
		u.User = url.UserPassword(f.User, f.Password)
	}
	s.SMTPURL = u.String()
	return s, nil
}

// written is a as people write it.
func written(a *mail.Address) string {
	if a.Name == "" {
		return a.Address
	}
	return a.String()
}

// Via is the mail server's name, or Resend.
func (s Settings) Via() string {
	if s.SMTPURL == "" {
		return "Resend"
	}
	u, err := url.Parse(s.SMTPURL)
	if err != nil {
		return "a mail server"
	}
	return u.Hostname()
}

// Mailer sends as s says.
func (s Settings) Mailer() notify.Mailer {
	if s.SMTPURL != "" {
		return &notify.SMTP{URL: s.SMTPURL}
	}
	return &notify.Resend{Key: s.ResendKey, KeyFile: s.ResendKeyFile}
}

// Send emails e now.
func (s Settings) Send(ctx context.Context, e release.Event) error {
	return (&notify.Notifier{Mailer: s.Mailer(), From: s.From, To: s.To}).Send(ctx, e)
}

// Store is the server's copy.
type Store struct {
	sealed.Value[Settings]
	// OnHost is set when the settings file on the server has a mailer: it wins.
	OnHost *Settings
}

// NewStore keeps the settings in secrets; without a box none can be made.
func NewStore(secrets sealed.Secrets, box sealed.Box) *Store {
	return &Store{Value: sealed.Value[Settings]{Name: "email", Secrets: secrets, Box: box}}
}

// Get returns the settings in use; nil: none.
func (s *Store) Get(ctx context.Context) (*Settings, error) {
	if s.OnHost != nil {
		return s.OnHost, nil
	}
	return s.Value.Get(ctx)
}

// Put stores new settings; nil forgets them.
func (s *Store) Put(ctx context.Context, next *Settings) error {
	if next != nil {
		v := *next
		v.Rev, next = rand.Text(), &v
	}
	return s.Value.Put(ctx, next)
}

// Dest is for notify.Notifier.
func (s *Store) Dest(ctx context.Context) (notify.Mailer, string, []string) {
	c, err := s.Get(ctx)
	if err != nil || c == nil {
		return nil, "", nil
	}
	return c.Mailer(), c.From, c.To
}

// Keeper is the agent's copy on disk.
type Keeper struct {
	Path, Key string // the sealed file and the master key

	mu   sync.Mutex
	read bool
	now  Settings
}

func (k *Keeper) load() error {
	if k.read {
		return nil
	}
	b, err := os.ReadFile(k.Path)
	if errors.Is(err, fs.ErrNotExist) {
		k.read = true
		return nil
	}
	if err != nil {
		return err
	}
	box, err := secret.Load(k.Key)
	if err != nil {
		return err
	}
	if b, err = box.Open(b); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &k.now); err != nil {
		return err
	}
	k.read = true
	return nil
}

// Sync takes over what the server has.
func (k *Keeper) Sync(s Settings) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	// An unreadable copy is replaced.
	if err := k.load(); err == nil && k.now.Rev == s.Rev {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	box, err := secret.Load(k.Key)
	if err != nil {
		return err
	}
	if b, err = box.Seal(b); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(k.Path), 0o700); err != nil {
		return err
	}
	if err := dnsconf.WriteFile(k.Path, b, 0o600); err != nil {
		return err
	}
	k.now, k.read = s, true
	return nil
}

// Send emails e, when there are settings.
func (k *Keeper) Send(ctx context.Context, e release.Event) error {
	k.mu.Lock()
	err, s := k.load(), k.now
	k.mu.Unlock()
	if err != nil {
		return err
	}
	if s.From == "" {
		return errors.New("no email settings")
	}
	return s.Send(ctx, e)
}
