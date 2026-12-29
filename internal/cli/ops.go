package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

func opsCommands() []*cobra.Command {
	return []*cobra.Command{newStatusCmd(), newTopCmd(), newPsCmd(), newMetricsCmd(), newIncidentsCmd(), newSLOCmd(), newLearnedCmd(), newReportCmd()}
}

func newStatusCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "status", Short: "What runs, what is wrong, and how the server is doing", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var asJSON bool
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var raw json.RawMessage
		if err := c.call(cmd.Context(), "GET", "/v1/status", nil, &raw); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		if asJSON {
			_, err := fmt.Fprintln(w, string(raw))
			return err
		}
		var st struct {
			OK          bool                  `json:"ok"`
			AgentSeen   *time.Time            `json:"agent_seen"`
			AgentLate   bool                  `json:"agent_late"`
			AgentErrors map[string]string     `json:"agent_errors"`
			Host        *plan.HostReading     `json:"host"`
			WatchSeen   *time.Time            `json:"watch_seen"`
			SitesDown   []string              `json:"sites_down"`
			Problems    []compile.StoredEvent `json:"problems"`
			Services    []struct {
				Project, Name, State, Release, Image string
			} `json:"services"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return err
		}
		if st.OK {
			_, _ = fmt.Fprintln(w, "Everything is running.")
		} else {
			_, _ = fmt.Fprintln(w, "Something needs you:")
		}
		switch {
		case st.AgentSeen == nil:
			_, _ = fmt.Fprintln(w, "  the agent has never reported (systemctl status zyphron-agent)")
		case st.AgentLate:
			_, _ = fmt.Fprintf(w, "  the agent last reported %s ago (systemctl status zyphron-agent)\n", ops.Span(time.Since(*st.AgentSeen)))
		}
		for what, err := range st.AgentErrors {
			_, _ = fmt.Fprintf(w, "  the agent could not apply %s: %s\n", what, err)
		}
		for _, u := range st.SitesDown {
			_, _ = fmt.Fprintf(w, "  %s is down as seen from outside\n", u)
		}
		for _, p := range st.Problems {
			_, _ = fmt.Fprintf(w, "  %s: %s (%s ago)\n", p.Service, p.Message, ops.Span(time.Since(p.At)))
		}
		if len(st.Services) > 0 {
			_, _ = fmt.Fprintln(w)
			tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "SERVICE\tSTATE\tRELEASE\tIMAGE")
			for _, s := range st.Services {
				_, _ = fmt.Fprintf(tw, "%s/%s\t%s\t%s\t%s\n", s.Project, s.Name, s.State, s.Release, s.Image)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
		}
		if h := st.Host; h != nil {
			gb := func(n uint64) float64 { return float64(n) / (1 << 30) }
			_, _ = fmt.Fprintf(w, "\nServer: %.1f of %.1f GB memory free", gb(h.MemoryAvailable), gb(h.MemoryTotal))
			for _, d := range h.Disks {
				_, _ = fmt.Fprintf(w, ", %s %.0f of %.0f GB free", d.Path, gb(d.Free), gb(d.Total))
			}
			_, _ = fmt.Fprintln(w)
		}
		if st.WatchSeen == nil {
			_, _ = fmt.Fprintln(w, "No outside monitor: run `zyphron watch` on a second machine to hear when this whole server is unreachable.")
		}
		return nil
	}
	return cmd
}

func newIncidentsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "incidents", Short: "List problems, how long they lasted and what Zyphron did about them", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var days int
	var timeline bool
	cmd.Flags().IntVar(&days, "days", 7, "how far back, 1 to 90")
	cmd.Flags().BoolVar(&timeline, "timeline", false, "show everything that happened during each")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var list []ops.Incident
		if err := c.call(cmd.Context(), "GET", fmt.Sprintf("/v1/incidents?days=%d", days), nil, &list); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		if len(list) == 0 {
			_, err := fmt.Fprintf(w, "No incidents in the last %d days.\n", days)
			return err
		}
		for _, i := range list {
			state := "open for " + ops.Span(i.Took(time.Now()))
			if ops.Momentary(i.Kind) {
				state = "reported"
			} else if i.EndedAt != nil {
				state = "over after " + ops.Span(i.Took(time.Now()))
			}
			_, _ = fmt.Fprintf(w, "%-5d %s  %s  %s, %s\n    %s\n", i.ID, i.StartedAt.Local().Format("2006-01-02 15:04"), i.Name(), i.Kind, state, i.Message)
			if timeline {
				for _, e := range i.Events {
					_, _ = fmt.Fprintf(w, "      %s  %-28s %s\n", e.At.Local().Format("01-02 15:04:05"), e.Kind, e.Message)
				}
			}
		}
		return nil
	}
	return cmd
}

func newSLOCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "slo", Short: "Show the share of requests each app answered and what is left of its error budget", Args: cobra.NoArgs,
		Long: `Show the share of requests each app answered, how long it was down, and what is
left of its error budget. Set a target with: zyphron services set shop/web --slo 99.9`}
	c := ownerFlags(cmd)
	var days int
	cmd.Flags().IntVar(&days, "days", 30, "how far back, 1 to 90 (releases look at 30)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var list []ops.SLO
		if err := c.call(cmd.Context(), "GET", fmt.Sprintf("/v1/slo?days=%d", days), nil, &list); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "SERVICE\tTARGET\tANSWERED\tREQUESTS\tDOWN\tBUDGET LEFT")
		for _, s := range list {
			target := ops.Percent(s.Target) + "%"
			if !s.Own {
				target += " (default)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s%%\t%d\t%s\t%.0f%%\n", s.Service, target, ops.Percent(s.Answered), s.Requests,
				ops.Span(time.Duration(s.Down)*time.Second), 100*s.Left)
		}
		return tw.Flush()
	}
	return cmd
}

func newLearnedCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "learned [project/service]", Short: "Show what Zyphron learned from how each app is used", Args: cobra.MaximumNArgs(1),
		Long: `Show what is usual for each app: its visitors by the hour, what one core serves,
the memory it needs and whether that only grows. Hours with an incident do not
count. Your own settings and limits always win.`}
	c := ownerFlags(cmd)
	var forget bool
	cmd.Flags().BoolVar(&forget, "forget", false, "start learning project/service anew from now")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		id := ""
		if len(args) == 1 {
			project, service, ok := strings.Cut(args[0], "/")
			if !ok {
				return fmt.Errorf("%q is not project/service", args[0])
			}
			if id = project + "-" + service; forget {
				return c.call(cmd.Context(), "POST", "/v1/projects/"+url.PathEscape(project)+"/services/"+url.PathEscape(service)+"/forget", nil, nil)
			}
		} else if forget {
			return errors.New("say what to forget: zyphron learned project/service --forget")
		}
		var list []ops.Learned
		if err := c.call(cmd.Context(), "GET", "/v1/learned", nil, &list); err != nil {
			return err
		}
		w, found := cmd.OutOrStdout(), false
		for _, l := range list {
			if id != "" && l.Service != id {
				continue
			}
			found = true
			_, _ = fmt.Fprintf(w, "%s, from %s\n", l.Service, l.From())
			for _, line := range l.Lines() {
				_, _ = fmt.Fprintf(w, "  %s\n", line)
			}
		}
		if id != "" && !found {
			return fmt.Errorf("%s has nothing deployed, or does not exist", args[0])
		}
		return nil
	}
	return cmd
}

func newReportCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "report", Short: "Sum up releases, incidents and what Zyphron did (also emailed on Mondays)", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var days int
	cmd.Flags().IntVar(&days, "days", 7, "how far back, 1 to 90")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var out struct{ Text string }
		if err := c.call(cmd.Context(), "GET", fmt.Sprintf("/v1/report?days=%d", days), nil, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), out.Text)
		return err
	}
	return cmd
}

// newDeleteCmd deletes a project, or a service given as <project>/<service>.
func newDeleteCmd(use, short, long string, path func(arg string) (string, error)) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short, Long: long, Args: cobra.ExactArgs(1)}
	c := ownerFlags(cmd)
	var yes bool
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		p, err := path(args[0])
		if err != nil {
			return err
		}
		if !yes {
			if err := typeToConfirm(cmd.InOrStdin(), cmd.OutOrStdout(), args[0]); err != nil {
				return err
			}
		}
		var out struct {
			Services    []string `json:"services"`
			KeptVolumes []string `json:"kept_volumes"`
		}
		if err := c.call(cmd.Context(), "DELETE", p, nil, &out); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(w, "%s deleted; the agent stops its containers now\n", args[0])
		if len(out.KeptVolumes) > 0 {
			_, _ = fmt.Fprintf(w, "its data is kept in these volumes: %s (docker volume rm deletes one)\n", strings.Join(out.KeptVolumes, ", "))
		}
		return nil
	}
	return cmd
}

func typeToConfirm(in io.Reader, out io.Writer, name string) error {
	_, _ = fmt.Fprintf(out, "This deletes %s, its releases, variables and domains. It cannot be undone; volumes are kept.\nType %s to go on: ", name, name)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != name {
		return errors.New("nothing was deleted")
	}
	return nil
}
