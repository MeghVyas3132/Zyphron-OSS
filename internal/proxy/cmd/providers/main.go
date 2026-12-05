// Command providers prints the DNS providers Zyphron supports, one per line;
// CI checks each is in Zyphron's Caddy build.
package main

import (
	"fmt"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
)

func main() {
	for _, p := range proxy.Providers() {
		fmt.Println(p)
	}
}
