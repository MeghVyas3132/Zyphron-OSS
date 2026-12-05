package cloudflare

//go:generate go run ./gen

import "net/netip"

// ranges are Cloudflare's addresses as published at
// https://www.cloudflare.com/ips-v4 and /ips-v6 (fetched 2026-12-04;
// refresh with go generate).
var ranges = parse(
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18",
	"108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17",
	"162.158.0.0/15", "104.16.0.0/13", "104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32",
	"2a06:98c0::/29", "2c0f:f248::/32",
)

func parse(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// Ranges are Cloudflare's address ranges.
func Ranges() []netip.Prefix { return append([]netip.Prefix(nil), ranges...) }

// Contains reports whether a is one of Cloudflare's addresses.
func Contains(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range ranges {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
