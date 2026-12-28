package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// The agent emails although the server is gone, also after its own restart.
func TestAgentKeepsTheEmailSettings(t *testing.T) {
	addr, mails := testutil.StartSMTP(t)
	dir := t.TempDir()
	key := filepath.Join(dir, "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	var known atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !known.Load() {
			http.NotFound(w, nil) // a server of an older version
			return
		}
		_ = json.NewEncoder(w).Encode(mailconf.Settings{From: "a@example.com", To: []string{"b@example.com"}, SMTPURL: "smtp://" + addr, Rev: "1"})
	}))
	k := &mailconf.Keeper{Path: filepath.Join(dir, "email"), Key: key}
	client := func() (Client, bool) { return Client{BaseURL: srv.URL}, true }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		followEmail(ctx, k, client, 5*time.Millisecond, slog.New(slog.DiscardHandler))
	}()
	ev := release.Event{ID: "1", Service: "zyphron", Kind: "incident.component_down", Message: "the database is down"}
	time.Sleep(20 * time.Millisecond)
	if err := k.Send(ctx, ev); err == nil {
		t.Fatal("sent without settings")
	}
	known.Store(true)
	for i := 0; k.Send(ctx, ev) != nil; i++ {
		if i > 200 {
			t.Fatal("settings never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	srv.Close()
	<-mails
	if err := (&mailconf.Keeper{Path: k.Path, Key: key}).Send(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
	if m := <-mails; !strings.Contains(m, "the database is down") {
		t.Fatal(m)
	}
}
