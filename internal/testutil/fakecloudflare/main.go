// Command fakecloudflare stands in for Cloudflare in a container: its API over
// HTTPS as api.cloudflare.com, and the DNS that serves what the API is told.
// Every other name is passed on to Docker's DNS.
//
// Usage: fakecloudflare <token> <zone> <host>. Names in the zone lead to the
// container called host. It reads /certs/cert.pem and key.pem.
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare/cftest"
)

const upstream = "127.0.0.11:53"

func main() {
	token, zone := os.Args[1], os.Args[2]
	api := cftest.Handler(token, zone)
	go func() {
		srv := &http.Server{Addr: ":443", Handler: http.StripPrefix("/client/v4", api), ReadHeaderTimeout: 10 * time.Second}
		log.Fatal(srv.ListenAndServeTLS("/certs/cert.pem", "/certs/key.pem"))
	}()
	pc, err := net.ListenPacket("udp", ":53")
	if err != nil {
		log.Fatal(err)
	}
	buf := make([]byte, 4096)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			log.Fatal(err)
		}
		q := append([]byte(nil), buf[:n]...)
		go func() {
			if a := answer(api, zone, q, from); a != nil {
				_, _ = pc.WriteTo(a, from)
			}
		}()
	}
}

func answer(api *cftest.API, zone string, q []byte, from net.Addr) []byte {
	var m dnsmessage.Message
	if err := m.Unpack(q); err != nil || len(m.Questions) != 1 {
		return nil
	}
	ask := m.Questions[0]
	name := strings.ToLower(strings.TrimSuffix(ask.Name.String(), "."))
	inZone := name == zone || strings.HasSuffix(name, "."+zone)
	if !inZone && name != "api.cloudflare.com" && name != "ns."+zone {
		return forward(q)
	}
	log.Printf("%s asks %s %s", from, ask.Type, name)
	m.Response, m.Authoritative, m.RecursionAvailable = true, true, true
	m.Additionals = nil
	add := func(n string, body dnsmessage.ResourceBody) {
		m.Answers = append(m.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(n + "."),
			Class: dnsmessage.ClassINET, TTL: 1}, Body: body})
	}
	ns := dnsmessage.MustNewName("ns." + zone + ".")
	soa := &dnsmessage.SOAResource{NS: ns, MBox: ns, Serial: 1, Refresh: 60, Retry: 60, Expire: 60, MinTTL: 1}
	switch {
	case ask.Type == dnsmessage.TypeA && (name == "api.cloudflare.com" || name == "ns."+zone):
		add(name, &dnsmessage.AResource{A: self()})
	case ask.Type == dnsmessage.TypeSOA && name == zone:
		add(name, soa)
	case ask.Type == dnsmessage.TypeA && inZone:
		as, _ := net.DefaultResolver.LookupNetIP(context.Background(), "ip4", os.Args[3])
		for _, a := range as {
			add(name, &dnsmessage.AResource{A: a.Unmap().As4()})
		}
	case ask.Type == dnsmessage.TypeNS && name == zone:
		add(name, &dnsmessage.NSResource{NS: ns})
	case ask.Type == dnsmessage.TypeTXT:
		for _, r := range api.Named(name) {
			if r.Type == "TXT" {
				add(name, &dnsmessage.TXTResource{TXT: []string{strings.Trim(r.Content, `"`)}})
			}
		}
	}
	if len(m.Answers) == 0 && inZone {
		m.Authorities = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(zone + "."),
			Class: dnsmessage.ClassINET, TTL: 1}, Body: soa}}
	}
	b, err := m.Pack()
	if err != nil {
		log.Print(err)
	}
	return b
}

func self() (ip [4]byte) {
	as, _ := net.InterfaceAddrs()
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			copy(ip[:], n.IP.To4())
		}
	}
	return ip
}

func forward(q []byte) []byte {
	c, err := net.DialTimeout("udp", upstream, 2*time.Second)
	if err != nil {
		return nil
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(q); err != nil {
		return nil
	}
	b := make([]byte, 4096)
	n, err := c.Read(b)
	if err != nil {
		return nil
	}
	return b[:n]
}
