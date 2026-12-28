package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func newDrillCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "drill", Short: "Try a live service out: how much it carries, and what happens when a copy ends or hangs",
		Long: `Try a live service out, best at its quietest hour. Nothing starts by itself.
Ctrl-C stops the drill. zyphron drill last tells how the last one went.`}
	run := func(kind, use, short string) *cobra.Command {
		q := plan.Drill{Kind: kind}
		sub := &cobra.Command{Use: use + " <project>/<service>", Args: cobra.ExactArgs(1), Short: short}
		c := ownerFlags(sub)
		if kind == plan.DrillLoad {
			sub.Flags().StringVar(&q.Path, "path", "", "page to ask for (default: the service's health path)")
			sub.Flags().IntVar(&q.MaxRate, "max-rate", 0, "most requests a second to try (default 200, at most 500)")
		} else {
			sub.Flags().BoolVar(&q.Anyway, "anyway", false, "also when it is the only copy: visitors get errors until it is back")
		}
		sub.RunE = func(cmd *cobra.Command, args []string) error {
			p, s, err := target(args[0])
			if err != nil {
				return err
			}
			ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer cancel()
			var st plan.DrillStatus
			if err := c.call(ctx, "POST", "/v1/projects/"+url.PathEscape(p)+"/services/"+url.PathEscape(s)+"/drill", q, &st); err != nil {
				return err
			}
			live := context.WithoutCancel(cmd.Context()) // Ctrl-C stops the drill, not the asking
			began, said, stopping := st.StartedAt, "", false
			for st.Running {
				if st.Doing != said && !stopping {
					said = st.Doing
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), said)
				}
				if ctx.Err() != nil && !stopping {
					stopping = true
					if err := c.call(live, "DELETE", "/v1/drill", nil, &st); err != nil {
						return err
					}
				}
				time.Sleep(time.Second)
				if err := c.call(live, "GET", "/v1/drill", nil, &st); err != nil {
					return err
				}
				if !st.StartedAt.Equal(began) {
					return errors.New("the agent restarted meanwhile and dropped the drill")
				}
			}
			return printDrill(cmd, st)
		}
		return sub
	}
	last := &cobra.Command{Use: "last", Args: cobra.NoArgs, Short: "How the last drill went"}
	lc := ownerFlags(last)
	last.RunE = func(cmd *cobra.Command, _ []string) error {
		var st plan.DrillStatus
		if err := lc.call(cmd.Context(), "GET", "/v1/drill", nil, &st); err != nil {
			return err
		}
		return printDrill(cmd, st)
	}
	cmd.AddCommand(run(plan.DrillLoad, "load", "Send more and more requests until something gives"),
		run(plan.DrillKill, "kill", "End one copy without warning and time its return"),
		run(plan.DrillHang, "hang", "Freeze one copy and time how long Zyphron takes to notice and restart it"), last)
	return cmd
}

func printDrill(cmd *cobra.Command, st plan.DrillStatus) error {
	w := cmd.OutOrStdout()
	if st.Drill == nil {
		_, _ = fmt.Fprintln(w, "No drill since the agent started; zyphron events has older ones.")
		return nil
	}
	if len(st.Steps) > 0 {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "REQUESTS/S\tSENT\tFAILED\t95% WITHIN")
		for _, s := range st.Steps {
			_, _ = fmt.Fprintf(tw, "%d\t%d\t%d\t%.0f ms\n", s.Rate, s.Requests, s.Failed, s.P95MS)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if st.Running {
		_, _ = fmt.Fprintf(w, "Going on: %s\n", st.Doing)
		return nil
	}
	_, _ = fmt.Fprintln(w, st.Result)
	return nil
}
