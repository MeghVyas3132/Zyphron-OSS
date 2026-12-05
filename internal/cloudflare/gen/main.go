// Command gen rewrites ranges.go from Cloudflare's published address lists.
package main

import (
	"bufio"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"
)

func main() {
	var all []string
	for _, u := range []string{"https://www.cloudflare.com/ips-v4", "https://www.cloudflare.com/ips-v6"} {
		resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(u) //nolint:noctx // a one-off generator
		if err != nil {
			log.Fatal(err)
		}
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			s := strings.TrimSpace(sc.Text())
			if s == "" {
				continue
			}
			if _, err := netip.ParsePrefix(s); err != nil {
				log.Fatalf("%s: %q: %v", u, s, err)
			}
			all = append(all, fmt.Sprintf("%q", s))
		}
		_ = resp.Body.Close()
	}
	if len(all) < 10 {
		log.Fatalf("only %d ranges: refusing to write", len(all))
	}
	b, err := os.ReadFile("ranges.go")
	if err != nil {
		log.Fatal(err)
	}
	re := regexp.MustCompile(`(?s)var ranges = parse\(.*?\n\)`)
	body := "var ranges = parse(\n\t" + strings.Join(all, ", ") + ",\n)"
	out := re.ReplaceAllLiteral(b, []byte(body))
	out = regexp.MustCompile(`fetched \d{4}-\d{2}-\d{2}`).ReplaceAll(out, []byte("fetched "+time.Now().Format("2006-01-02")))
	if err := os.WriteFile("ranges.go", out, 0o644); err != nil { //nolint:gosec // a fixed source file name
		log.Fatal(err)
	}
}
