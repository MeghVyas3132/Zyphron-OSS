package notify_test

import (
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func TestSMTPHeaders(t *testing.T) {
	addr, mails := testutil.StartSMTP(t)
	s := &notify.SMTP{URL: "smtp://" + addr}
	m := notify.Message{From: "Zoë <ops@example.com>", To: []string{"a@example.com", "Bob <b@example.com>"}, Subject: "hello\r\nBcc: evil@example.com", Text: "hi"}
	if err := s.Send(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-mails:
		if !strings.Contains(got, "From: =?utf-8?q?Zo=C3=AB?= <ops@example.com>\n") || !strings.Contains(got, "To: <a@example.com>, \"Bob\" <b@example.com>\n") ||
			strings.Contains(got, "\nBcc:") {
			t.Fatal(got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no email")
	}
	for _, bad := range []string{"a@example.com\r\nBcc: evil@example.com", "nobody"} {
		m.From = bad
		if err := s.Send(t.Context(), m); err == nil {
			t.Errorf("sent from %q", bad)
		}
	}
}
