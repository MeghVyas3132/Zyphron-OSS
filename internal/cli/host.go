package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

func hostCommands() []*cobra.Command {
	return []*cobra.Command{newRebootCmd(), newDiskCmd(), newTokensCmd(), newDrillCmd()}
}

func newRebootCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "reboot", Args: cobra.NoArgs, Short: "Restart the server: now, at a time or at its quietest hour; without a flag, say whether it needs to",
		Long: `Restart the server. Every site is away meanwhile. Zyphron waits for releases
and backups to end, and afterwards checks that everything that ran runs again.`}
	c := ownerFlags(cmd)
	var at string
	var now, quiet, cancel bool
	cmd.Flags().BoolVar(&now, "now", false, "restart within a minute")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "restart at the quietest hour of the next day, once Zyphron knows it")
	cmd.Flags().StringVar(&at, "at", "", "restart at this time, e.g. 2027-01-02T03:00:00+01:00")
	cmd.Flags().BoolVar(&cancel, "cancel", false, "cancel the planned restart")
	cmd.MarkFlagsMutuallyExclusive("now", "quiet", "at", "cancel")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		type status struct {
			plan.RebootStatus
			Quiet *time.Time `json:"quiet"`
		}
		var st status
		ask := func(method string, when time.Time) error {
			var body any
			if !when.IsZero() {
				body = map[string]any{"at": when}
			}
			return c.call(cmd.Context(), method, "/v1/server/reboot", body, &st)
		}
		var err error
		switch {
		case cancel:
			err = ask("DELETE", time.Time{})
		case now:
			err = ask("POST", time.Now())
		case at != "":
			t, perr := time.Parse(time.RFC3339, at)
			if perr != nil {
				return fmt.Errorf("--at: %w", perr)
			}
			if t.Before(time.Now()) {
				return fmt.Errorf("--at %s is in the past", at)
			}
			err = ask("POST", t)
		default:
			if err = ask("GET", time.Time{}); err == nil && quiet {
				if st.Quiet == nil {
					return fmt.Errorf("the quietest hour is not known yet: give --at")
				}
				err = ask("POST", *st.Quiet)
			}
		}
		if err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		switch {
		case st.Restarting:
			_, _ = fmt.Fprintln(w, "The server is restarting.")
		case !st.At.IsZero():
			_, _ = fmt.Fprintf(w, "The server restarts at %s.\n", st.At.Local().Format(time.RFC1123Z))
		case st.Needed:
			_, _ = fmt.Fprintln(w, "An installed update waits for a restart: zyphron reboot --quiet, --at or --now")
		default:
			_, _ = fmt.Fprintln(w, "No update waits for a restart.")
		}
		if st.Busy != "" && !st.At.IsZero() {
			_, _ = fmt.Fprintf(w, "It waits: %s.\n", st.Busy)
		}
		if len(st.Alone) > 0 {
			_, _ = fmt.Fprintf(w, "Docker does not start these by itself, so Zyphron will: %s\n", strings.Join(st.Alone, ", "))
		}
		return nil
	}
	return cmd
}

func newDiskCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "disk", Args: cobra.NoArgs, Short: "What images take on the disk; --clean removes what old releases left"}
	c := ownerFlags(cmd)
	var clean, all bool
	cmd.Flags().BoolVar(&clean, "clean", false, "remove images old releases left")
	cmd.Flags().BoolVar(&all, "all", false, "with --clean: every image nothing uses; one built on the server cannot be pulled again")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		method, path := "GET", "/v1/server/disk"
		if clean {
			method, path = "POST", "/v1/server/disk/clean"
			if all {
				path += "?all=true"
			}
		} else if all {
			return fmt.Errorf("--all goes with --clean")
		}
		var st plan.DiskStatus
		if err := c.call(cmd.Context(), method, path, nil, &st); err != nil {
			return err
		}
		gb := func(b int64) float64 { return float64(b) / (1 << 30) }
		w := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(w, "%d images, up to %.1f GB\n%d of them (%.1f GB) are left from old releases\nNothing uses %d others (%.1f GB), which Zyphron did not pull\n",
			st.Images, gb(st.Bytes), st.Unused, gb(st.UnusedBytes), st.Others, gb(st.OthersBytes))
		if st.Cleaning {
			_, _ = fmt.Fprintln(w, "Unused ones are being removed; zyphron events says when that is done.")
		}
		return nil
	}
	return cmd
}

func newTokensCmd() *cobra.Command {
	list := &cobra.Command{Use: "tokens", Args: cobra.NoArgs, Short: "Tokens that open the API: list, create and revoke them"}
	lc := ownerFlags(list)
	list.RunE = func(cmd *cobra.Command, _ []string) error {
		var ts []db.Token
		if err := lc.call(cmd.Context(), "GET", "/v1/tokens", nil, &ts); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tKIND\tNAME\tMADE\tLAST USED")
		for _, t := range ts {
			used := "-"
			if t.LastUsedAt != nil {
				used = ops.Span(time.Since(*t.LastUsedAt)) + " ago"
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", t.ID, t.Kind, t.Name, t.CreatedAt.Format(time.DateOnly), used)
		}
		return tw.Flush()
	}
	create := &cobra.Command{Use: "create <what it is for>", Args: cobra.ExactArgs(1), Short: "Create an owner token and print it, once"}
	cc := ownerFlags(create)
	create.RunE = func(cmd *cobra.Command, args []string) error {
		var out struct{ Token string }
		if err := cc.call(cmd.Context(), "POST", "/v1/tokens", map[string]string{"name": args[0]}, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), out.Token)
		return err
	}
	revoke := &cobra.Command{Use: "revoke <id>", Args: cobra.ExactArgs(1), Short: "Revoke an owner token"}
	rc := ownerFlags(revoke)
	revoke.RunE = func(cmd *cobra.Command, args []string) error {
		return rc.call(cmd.Context(), "DELETE", "/v1/tokens/"+args[0], nil, nil)
	}
	list.AddCommand(create, revoke)
	return list
}
