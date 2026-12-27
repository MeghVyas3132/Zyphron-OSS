//go:build integration

package runtime

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// The promises project networks rest on: containers on different networks do
// not reach each other, and a container that publishes ports (Caddy) joins and
// leaves networks without failing a request.
func TestNetworksIsolateAndJoinLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = "net-" + time.Now().Format("150405.000")
	const image = "nginx:1.29-alpine"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	base := "zy-" + strings.ReplaceAll(rt.Scope, ".", "-")
	// "0..." sorts before the edge's network: by name alone Docker would move
	// the edge's ports there.
	edgeNet, a, b, first := base+"-edge", base+"-app-a", base+"-app-b", "0"+base
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			_ = rt.Remove(context.Background(), o.ID)
		}
		for _, n := range []string{edgeNet, a, b, first} {
			_ = rt.RemoveNetwork(context.Background(), n)
		}
	})
	port := 20000 + int(time.Now().UnixNano()%20000)
	run := func(name string, port int, nets ...string) string {
		t.Helper()
		for _, n := range nets {
			if err := rt.EnsureNetwork(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
		c := plan.Container{Service: name, Name: base + "-" + name, Image: image, Networks: nets, MemoryMB: 64}
		if port > 0 {
			c.Ports = []plan.Port{{HostIP: "127.0.0.1", Host: port, Container: 80}}
		}
		id, err := rt.Create(ctx, c, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	edge := run("edge", port, edgeNet)
	run("a", 0, a)
	run("b", 0, b)
	reach := func(from, to string) bool {
		code, _ := rt.Exec(ctx, base+"-"+from, []string{"wget", "-q", "-T", "2", "-O", "/dev/null", "http://" + to}, nil, nil, nil)
		return code == 0
	}
	ipOf := func(name string) string {
		var out strings.Builder
		_, _ = rt.Exec(ctx, base+"-"+name, []string{"hostname", "-i"}, nil, &out, nil)
		return strings.Fields(out.String())[0]
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get(url); err == nil {
			_ = resp.Body.Close()
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	if !reach("a", "127.0.0.1") {
		t.Fatal("the check itself does not work")
	}
	if ip := ipOf("b"); reach("a", ip) || reach("a", "b") {
		t.Fatal("a reaches b across networks")
	}

	var ok, failed atomic.Int64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { // new connections all along
		defer close(done)
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := c.Get(url)
			if err != nil {
				failed.Add(1)
				continue
			}
			_ = resp.Body.Close()
			ok.Add(1)
		}
	}()
	if err := rt.EnsureNetwork(ctx, first); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{a, b, first} {
		if err := rt.Connect(ctx, n, edge); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !reach("edge", "a") || !reach("edge", "b") {
		t.Fatal("the edge does not reach the projects it joined")
	}
	if ip := ipOf("b"); reach("a", ip) {
		t.Fatal("the edge joining both networks connected them")
	}
	obs, _ := rt.List(ctx)
	if o, _ := findByID(obs, edge); len(o.Networks) != 4 {
		t.Fatalf("listed networks %v", o.Networks)
	}
	if err := rt.Disconnect(ctx, first, edge); err != nil {
		t.Fatal(err)
	}
	if err := rt.Disconnect(ctx, b, edge); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	close(stop)
	<-done
	if failed.Load() != 0 || ok.Load() < 50 {
		t.Fatalf("%d requests answered, %d failed while the edge joined and left networks", ok.Load(), failed.Load())
	}
	t.Logf("%d requests, none failed", ok.Load())
	nets, err := rt.ManagedNetworks(ctx)
	if err != nil || !slices.Contains(nets, a) || len(nets) != 4 {
		t.Fatalf("managed networks %v %v", nets, err)
	}
	// A stopped container still names its networks (its network must be kept).
	if err := rt.Stop(ctx, edge, time.Second); err != nil {
		t.Fatal(err)
	}
	// Docker answers the stop before its list shows it (the state is saved to
	// disk in between).
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		obs, _ = rt.List(ctx)
		o, _ := findByID(obs, edge)
		if !o.Running && slices.Contains(o.Networks, a) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a stopped container lists %+v", o)
		}
	}
}

// Only Caddy's network has IPv6: visitors keep their address there, and apps
// need none.
func TestIPv6Network(t *testing.T) {
	ctx := context.Background()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	base := "zy-v6-" + time.Now().Format("150405")
	rt.Scope, rt.IPv6Network = base, base+"-edge"
	for _, n := range []string{base + "-edge", base + "-app"} {
		t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), n) })
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			t.Fatal(err)
		}
		in, err := rt.cli.NetworkInspect(ctx, n, client.NetworkInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if want := n == rt.IPv6Network; in.Network.EnableIPv6 != want {
			t.Errorf("%s: IPv6 %v, want %v", n, in.Network.EnableIPv6, want)
		}
	}
}
