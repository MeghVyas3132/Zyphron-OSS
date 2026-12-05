package cli

import (
	"fmt"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/spf13/cobra"
)

func newBallastCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "ballast <bytes>",
		Short:  "Hold memory until stopped (run by the agent's ballast container)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.ParseUint(args[0], 10, 64)
			if err != nil || n == 0 {
				return fmt.Errorf("bytes: want a positive number, not %q", args[0])
			}
			b := holdMemory(n)
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			<-ctx.Done()
			_ = b[len(b)-1] // keep it alive until the end
			return nil
		},
	}
}

// holdMemory allocates n bytes and writes to every page, so the kernel backs
// all of them.
func holdMemory(n uint64) []byte {
	b := make([]byte, n)
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
	return b
}
