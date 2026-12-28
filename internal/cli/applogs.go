package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

type appLogs struct {
	of, last, search string
	limit            int
	follow           bool
	poll             time.Duration
}

// isApp tells shop/web and container:db from a run's id.
func isApp(arg string) bool {
	return strings.Contains(arg, "/") || strings.HasPrefix(arg, "container:")
}

func (l appLogs) print(cmd *cobra.Command, c *ownerClient) error {
	q := url.Values{"of": {l.of}, "last": {l.last}, "limit": {fmt.Sprint(l.limit)}}
	if l.search != "" {
		q.Set("search", l.search)
	}
	w := cmd.OutOrStdout()
	for first := true; ; first = false {
		var a plan.LogAnswer
		if err := c.call(cmd.Context(), "GET", "/v1/logs?"+q.Encode(), nil, &a); err != nil {
			return err
		}
		if first {
			if a.More {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "There are older lines in that time: raise --lines to see them.")
			}
			if a.Unread {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "The log is long: only its latest 50000 lines were searched.")
			}
			if len(a.Lines) == 0 && !l.follow {
				_, err := fmt.Fprintf(w, "%s wrote nothing like that in the last %s.\n", l.of, l.last)
				return err
			}
		}
		printLines(w, a.Lines)
		if !l.follow {
			return nil
		}
		if n := len(a.Lines); n > 0 {
			q.Set("after", a.Lines[n-1].At.Format(time.RFC3339Nano))
			q.Set("limit", "2000")
		}
		select {
		case <-cmd.Context().Done():
			return nil
		case <-time.After(l.poll):
		}
	}
}

func printLines(w io.Writer, lines []plan.LogLine) {
	for _, l := range lines {
		_, _ = fmt.Fprintf(w, "%s %s  %s\n", l.At.Local().Format("2006-01-02 15:04:05"), l.Container, l.Text)
	}
}

func newPsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "ps", Short: "Every container on the server, running or not", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var asJSON bool
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var raw json.RawMessage
		if err := c.call(cmd.Context(), "GET", "/v1/containers", nil, &raw); err != nil {
			return err
		}
		if asJSON {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), string(raw))
			return err
		}
		var cs []plan.ContainerInfo
		if err := json.Unmarshal(raw, &cs); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "CONTAINER\tSTATUS\tIMAGE\tRUN BY")
		for _, i := range cs {
			by := "you"
			if i.Managed {
				by = "Zyphron"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", i.Name, i.Status, i.Image, by)
		}
		return tw.Flush()
	}
	return cmd
}
