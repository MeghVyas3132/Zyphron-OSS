//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func TestEmailSettings(t *testing.T) {
	e := newEnv(t, 4096)
	key := filepath.Join(t.TempDir(), "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	st := mailconf.NewStore(e.d, box)
	e.h, _ = NewServer(Config{Store: e.d, Model: e.d, Email: st})
	n := &notify.Notifier{Dest: st.Dest}
	go n.Run(t.Context())

	if got := e.call("GET", "/v1/email", "", http.StatusOK); got["set"] != false {
		t.Fatal(got)
	}
	e.call("POST", "/v1/email/test", "", http.StatusConflict)
	n.Notify([]release.Event{{ID: "0", Service: "web", Kind: "incident.oom"}}) // to nobody
	// Settings no email goes out with are not kept.
	e.call("PUT", "/v1/email", `{"from":"a@example.com","to":"b@example.com","server":"127.0.0.1:1"}`, http.StatusUnprocessableEntity)
	if got := e.call("GET", "/v1/email", "", http.StatusOK); got["set"] != false {
		t.Fatal(got)
	}

	addr, mails := testutil.StartSMTP(t)
	next := func(want string) {
		t.Helper()
		select {
		case m := <-mails:
			if !strings.Contains(m, want) {
				t.Fatalf("want %q in %s", want, m)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no email")
		}
	}
	e.call("PUT", "/v1/email", `{"from":"a@example.com","to":"b@example.com","server":"`+addr+`"}`, http.StatusOK)
	next("Emails work")
	// The running server uses them at once.
	n.Notify([]release.Event{{ID: "1", Service: "web", Kind: "incident.oom", Message: "out of memory"}})
	next("out of memory")
	rec := do(t, e.h, "GET", "/v1/agent/email", e.agent, "")
	var s mailconf.Settings
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil || s.From != "a@example.com" || s.Rev == "" {
		t.Fatalf("%v %s", err, rec.Body)
	}
	if rec := do(t, e.h, "GET", "/v1/agent/email", e.owner, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the owner's token reads the agent's: %d", rec.Code)
	}
	e.call("DELETE", "/v1/email", "", http.StatusNoContent)
	n.Notify([]release.Event{{ID: "2", Service: "web", Kind: "incident.oom"}})
	if got := e.call("GET", "/v1/email", "", http.StatusOK); got["set"] != false {
		t.Fatal(got)
	}
	// The settings file on the server wins. Its own store: this is set before a server starts.
	host := mailconf.NewStore(e.d, box)
	host.OnHost = &mailconf.Settings{From: "host@example.com", To: []string{"b@example.com"}, SMTPURL: "smtp://" + addr}
	e.h, _ = NewServer(Config{Store: e.d, Model: e.d, Email: host})
	e.call("PUT", "/v1/email", `{}`, http.StatusConflict)
	e.call("POST", "/v1/email/test", "", http.StatusNoContent)
	next("host@example.com") // and nothing about event 2 before it
}
