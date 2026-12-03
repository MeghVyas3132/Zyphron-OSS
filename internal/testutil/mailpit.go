//go:build integration

package testutil

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// StartMailpit runs a throwaway axllent/mailpit and returns its SMTP address
// and API URL. The container is removed when the test ends.
func StartMailpit(t testing.TB) (smtpAddr, apiURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	smtpPort, apiPort := FreePort(t), FreePort(t)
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
			if resp.StatusCode == http.StatusOK {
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
