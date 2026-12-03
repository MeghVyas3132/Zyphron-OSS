//go:build integration

package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func TestSMTPDeliversToMailpit(t *testing.T) {
	smtpAddr, api := testutil.StartMailpit(t)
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
