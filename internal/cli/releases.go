package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

func newReleasesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "releases <project>/<service>", Short: "List a service's releases and their outcome", Args: cobra.ExactArgs(1)}
	c := ownerFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		var recs []struct {
			ID        string          `json:"id"`
			Image     string          `json:"image"`
			Strategy  string          `json:"strategy"`
			Status    string          `json:"status"`
			CreatedAt time.Time       `json:"created_at"`
			Summary   json.RawMessage `json:"summary"`
		}
		if err := c.call(cmd.Context(), "GET", servicePath(project, service)+"/releases", nil, &recs); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "RELEASE\tSTATUS\tCREATED\tIMAGE\tOUTCOME")
		for _, r := range recs {
			var sum struct{ Message string }
			_ = json.Unmarshal(r.Summary, &sum)
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Status, r.CreatedAt.Local().Format("2006-01-02 15:04"), r.Image, sum.Message)
		}
		return tw.Flush()
	}
	return cmd
}

func newEventsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "events", Short: "Show release events (every decision with its numbers)", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var after int64
	var follow bool
	cmd.Flags().Int64Var(&after, "after", 0, "only events after this cursor")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep waiting for new events")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		for {
			var evs []struct {
				Seq     int64              `json:"seq"`
				Service string             `json:"service"`
				Release string             `json:"release"`
				Kind    string             `json:"kind"`
				Message string             `json:"message"`
				Numbers map[string]float64 `json:"numbers"`
				At      time.Time          `json:"at"`
			}
			if err := c.call(cmd.Context(), "GET", "/v1/events?after="+strconv.FormatInt(after, 10), nil, &evs); err != nil {
				return err
			}
			from := after
			for _, e := range evs {
				if e.Seq <= after {
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s  %-14s %-10s %-26s %s\n", e.At.Local().Format("15:04:05"), e.Service, e.Release, e.Kind, e.Message)
				after = e.Seq
			}
			if after > from {
				continue // one answer holds a part of them
			}
			if !follow {
				return nil
			}
			select {
			case <-cmd.Context().Done():
				return nil
			case <-time.After(2 * time.Second):
			}
		}
	}
	return cmd
}
