// Visitor plays outside visitors of a site during a rehearsal: HTTP/1.1 with
// and without keep-alive, HTTP/2 and HTTP/3, each over IPv4 and IPv6, at a
// steady rate until it is interrupted. It reports every failed request, and
// every answer that says the site saw another address than the visitor's own.
//
// The site answers with "<who> <client address>". It is a module of its own so
// that Zyphron does not depend on an HTTP/3 client.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

type result struct {
	OK       int            `json:"ok"`
	Failed   int            `json:"failed"`
	Retried  int            `json:"retried,omitempty"`
	By       map[string]int `json:"by"`   // answers by who gave them
	Last     string         `json:"last"` // who answered last
	WrongIP  int            `json:"wrong_ip"`
	Errors   []string       `json:"errors,omitempty"`
	LongestS float64        `json:"longest_s"`
}

func main() {
	host := flag.String("host", "", "site name")
	v4 := flag.String("v4", "", "server's IPv4 address")
	v6 := flag.String("v6", "", "server's IPv6 address")
	from4 := flag.String("from4", "", "this visitor's IPv4 address, as the site must see it")
	from6 := flag.String("from6", "", "this visitor's IPv6 address")
	every := flag.Duration("every", 50*time.Millisecond, "pause between requests of each client")
	h3 := flag.Bool("h3", true, "also HTTP/3")
	forge := flag.Bool("forge", false, "claim another address in Cf-Connecting-Ip and X-Real-Ip")
	path := flag.String("path", "/", "path to ask for")
	cdn := flag.String("cdn", "", "play a CDN: name this visitor address in Cf-Connecting-Ip; the site must see it")
	live := flag.String("live", "", "file rewritten every second with the results so far")
	flag.Parse()
	named := *cdn
	if *cdn != "" {
		*from4, *from6 = *cdn, *cdn
	} else if *forge {
		named = "6.6.6.6"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	conf := func() *tls.Config { return &tls.Config{InsecureSkipVerify: true, ServerName: *host} } // the rehearsal's own CA
	var mu sync.Mutex
	results := map[string]*result{}
	var wg sync.WaitGroup
	start := func(name, addr, from string, rt http.RoundTripper, scheme string) {
		r := &result{By: map[string]int{}}
		results[name] = r
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := &http.Client{Transport: rt, Timeout: 25 * time.Second}
			for ctx.Err() == nil {
				began := time.Now()
				who, ip, err := get(c, scheme+"://"+*host+*path, named)
				// The server promises it did nothing with a rejected HTTP/3 request
				// (RFC 9114, 4.1.1): like a browser, ask again on a new connection.
				var h3err *http3.Error
				rejected := errors.As(err, &h3err) && h3err.ErrorCode == http3.ErrCodeRequestRejected
				if rejected {
					c.CloseIdleConnections()
					who, ip, err = get(c, scheme+"://"+*host+*path, named)
				}
				took := time.Since(began)
				mu.Lock()
				r.LongestS = max(r.LongestS, took.Seconds())
				if rejected {
					r.Retried++
				}
				if err != nil {
					r.Failed++
					if len(r.Errors) < 5 {
						r.Errors = append(r.Errors, time.Now().Format("15:04:05.000 ")+err.Error())
					}
				} else {
					r.OK++
					r.By[who]++
					r.Last = who
					if from != "" && !net.ParseIP(ip).Equal(net.ParseIP(from)) {
						r.WrongIP++
						if len(r.Errors) < 5 {
							r.Errors = append(r.Errors, "seen as "+ip)
						}
					}
				}
				mu.Unlock()
				time.Sleep(*every)
			}
		}()
	}
	mu.Lock()
	for _, a := range []struct{ v, addr, from string }{{"v4", *v4, *from4}, {"v6", *v6, *from6}} {
		if a.addr == "" {
			continue
		}
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			return (&net.Dialer{Timeout: 20 * time.Second}).DialContext(ctx, network, net.JoinHostPort(a.addr, port))
		}
		start(a.v+"-http-fresh", a.addr, a.from, &http.Transport{DialContext: dial, TLSClientConfig: conf(), DisableKeepAlives: true}, "http") // and follows a redirect to HTTPS
		start(a.v+"-h1-keepalive", a.addr, a.from, &http.Transport{DialContext: dial, TLSClientConfig: conf(),
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}, "https")
		start(a.v+"-h1-fresh", a.addr, a.from, &http.Transport{DialContext: dial, TLSClientConfig: conf(), DisableKeepAlives: true}, "https")
		start(a.v+"-h2", a.addr, a.from, &http.Transport{DialContext: dial, TLSClientConfig: conf(), ForceAttemptHTTP2: true}, "https")
		if *h3 {
			start(a.v+"-h3", a.addr, a.from, &http3.Transport{TLSClientConfig: conf(),
				Dial: func(ctx context.Context, _ string, tc *tls.Config, qc *quic.Config) (*quic.Conn, error) {
					return quic.DialAddrEarly(ctx, net.JoinHostPort(a.addr, "443"), tc, qc)
				}}, "https")
		}
	}
	mu.Unlock()
	report := func() []byte {
		mu.Lock()
		defer mu.Unlock()
		b, _ := json.MarshalIndent(results, "", " ")
		return b
	}
	for ctx.Err() == nil {
		if *live != "" {
			_ = os.WriteFile(*live+".tmp", report(), 0o600)
			_ = os.Rename(*live+".tmp", *live)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	wg.Wait()
	fmt.Println(string(report()))
	for _, r := range results {
		if r.Failed > 0 || r.WrongIP > 0 || r.OK == 0 {
			os.Exit(1)
		}
	}
}

func get(c *http.Client, url, named string) (who, ip string, err error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	if named != "" {
		req.Header.Set("Cf-Connecting-Ip", named)
		req.Header.Set("X-Real-Ip", "6.6.6.6")
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("status %d", resp.StatusCode)
	}
	line, _, _ := strings.Cut(string(b), "\n") // the rest is padding
	who, ip, _ = strings.Cut(strings.TrimSpace(line), " ")
	return who, ip, nil
}
