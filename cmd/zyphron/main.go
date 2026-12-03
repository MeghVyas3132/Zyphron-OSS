// Command zyphron is the Zyphron server, node agent and CLI in one binary.
package main

import (
	"fmt"
	"os"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
)

func main() {
	if err := cli.NewRoot().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
