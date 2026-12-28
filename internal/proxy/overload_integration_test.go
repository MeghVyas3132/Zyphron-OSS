//go:build integration

package proxy

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// An app that does not answer gets no more than its share of open requests; the
// rest are told so, and the site next to it does not notice.
func TestCaddyBoundsAnOverloadedApp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, origin, httpPort := ourCaddy(t, ctx, "caddy-overload")
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Format("150405")
	network := "zyphron-overload-" + stamp
	if err := rt.EnsureNetwork(ctx, network); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), network) })
	obs, err := rt.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range obs {
		if strings.HasPrefix(o.Name, "zy-it-caddy-overload-") && o.Running {
			if err := rt.Connect(ctx, network, o.ID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Remove(context.Background(), o.ID) }) // before its network
		}
	}
	var routes []plan.Route
	for _, app := range []string{"slow", "next"} {
		run(t, ctx, rt, plan.Container{Service: app, Name: "zy-it-" + app + "-" + stamp, Image: "traefik/whoami:v1.10", Env: map[string]string{"WHOAMI_NAME": app}, Networks: []string{network}})
		routes = append(routes, plan.Route{Hosts: []string{app + ".test"}, Upstreams: []plan.Upstream{{Service: app, Port: 80, Weight: 1}}})
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("zy-it-%s-%s:%d", s, stamp, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80}}
	if err := a.Apply(ctx, routes); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", httpPort)
	waitServing(t, url, "slow.test")
	waitServing(t, url, "next.test")

	var mu sync.Mutex
	codes := map[int]int{}
	var slowest time.Duration // refusal
	var wg sync.WaitGroup
	client := &http.Client{Transport: &http.Transport{}, Timeout: time.Minute}
	for i := range maxInFlight + 200 {
		if i%20 == 0 {
			time.Sleep(40 * time.Millisecond) // not all at once: the test machine's own queue would refuse them
		}
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url+"?wait=30s", nil)
			req.Host = "slow.test"
			code, asked := 0, time.Now()
			if resp, err := client.Do(req); err == nil {
				code = resp.StatusCode
				_ = resp.Body.Close()
			} else if i%100 == 0 {
				t.Log(err)
			}
			mu.Lock()
			codes[code]++
			if code == http.StatusServiceUnavailable {
				slowest = max(slowest, time.Since(asked))
			}
			mu.Unlock()
		})
	}
	time.Sleep(8 * time.Second) // the share is full
	for range 20 {
		if got := share(t, url, "next.test", "next", 1); got != 1 {
			t.Fatal("the site next to it did not answer")
		}
	}
	wg.Wait()
	if codes[200] < maxInFlight*9/10 || codes[200] > maxInFlight+20 || codes[503] < 150 {
		t.Fatalf("answers: %v, want about %d of 200 and the rest 503", codes, maxInFlight)
	}
	if slowest > 3*time.Second { // held, they would use up Caddy's memory all the same
		t.Fatalf("a request was refused only after %s", slowest)
	}
	waitServing(t, url, "slow.test") // and it recovers
}
