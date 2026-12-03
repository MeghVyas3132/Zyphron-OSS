//go:build integration

package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// startMailpit runs axllent/mailpit and returns its SMTP and API addresses.
func startMailpit(t *testing.T) (smtpAddr, apiURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	smtpPort, apiPort := testutil.FreePort(t), testutil.FreePort(t)
	c := plan.Container{Service: "mailpit", Name: fmt.Sprintf("zy-it-mailpit-%d", smtpPort), Image: "axllent/mailpit:v1.27",
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: smtpPort, Container: 1025}, {HostIP: "127.0.0.1", Host: apiPort, Container: 8025}}}
	if err := rt.Pull(ctx, c.Image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, c, map[string]string{"art.zyphron.test": "mailpit"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	apiURL = fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	for {
		if resp, err := http.Get(apiURL + "/readyz"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				return fmt.Sprintf("127.0.0.1:%d", smtpPort), apiURL
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("mailpit never became ready")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func TestSMTPDeliversToMailpit(t *testing.T) {
	smtpAddr, api := startMailpit(t)
	m := Render(rollback(), nil)
	m.From, m.To = "Zyphron <ops@zyphron.test>", []string{"owner@example.com"}
	m.Subject += " — ünïcode"
	if err := (&SMTP{URL: "smtp://" + smtpAddr}).Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(api + "/api/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var list struct {
		Messages []struct {
			ID      string                     `json:"ID"`
			Subject string                     `json:"Subject"`
			To      []struct{ Address string } `json:"To"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list.Messages) != 1 || list.Messages[0].Subject != m.Subject || list.Messages[0].To[0].Address != "owner@example.com" {
		t.Fatalf("mailpit has %+v", list.Messages)
	}
	body, err := http.Get(api + "/api/v1/message/" + list.Messages[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Body.Close() }()
	var msg struct{ Text string }
	_ = json.NewDecoder(body.Body).Decode(&msg)
	if !strings.Contains(msg.Text, "candidate 5xx 4.0% > limit 1.0%") || !strings.Contains(msg.Text, "4.00%") {
		t.Fatalf("body = %q", msg.Text)
	}
}
