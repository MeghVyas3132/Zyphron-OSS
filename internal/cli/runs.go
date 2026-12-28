package cli

import (
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

func runCommands() []*cobra.Command {
	return []*cobra.Command{newRunCmd(), newRunsCmd(), newLogsCmd()}
}

func newRunCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "run <project>/<service>", Short: "Run a service's pipeline: checkout, test, build, release",
		Args: cobra.ExactArgs(1)}
	c := ownerFlags(cmd)
	var ref, repo string
	cmd.Flags().StringVar(&ref, "ref", "", "branch, tag or commit to run (default for a linked service: its deploy branch)")
	cmd.Flags().StringVar(&repo, "repo", "", "a git repository on the server, under its --local-repos directory")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		body := map[string]string{}
		if ref != "" {
			body["ref"] = ref
		}
		if repo != "" {
			body["repo"] = repo
		}
		var out struct{ ID string }
		if err := c.call(cmd.Context(), "POST", servicePath(project, service)+"/runs", body, &out); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "run %s started; follow it with: zyphron logs %s --follow\n", out.ID, out.ID)
		return nil
	}
	return cmd
}

type runRecord struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Service   string    `json:"service"`
	Trigger   string    `json:"trigger"`
	Ref       string    `json:"ref"`
	SHA       string    `json:"sha"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

func newRunsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "runs", Short: "List recent pipeline runs", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var project string
	cmd.Flags().StringVar(&project, "project", "", "only this project's runs")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		path := "/v1/runs"
		if project != "" {
			path += "?project=" + url.QueryEscape(project)
		}
		var runs []runRecord
		if err := c.call(cmd.Context(), "GET", path, nil, &runs); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "RUN\tSERVICE\tTRIGGER\tREF\tCOMMIT\tSTATUS\tCREATED")
		for _, r := range runs {
			sha := r.SHA
			if len(sha) > 7 {
				sha = sha[:7]
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s/%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Project, r.Service, r.Trigger, r.Ref, sha, r.Status,
				r.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		return tw.Flush()
	}
	return cmd
}

func newLogsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "logs <run> | <project>/<service> | container:<name>",
		Short: "Show the output of a pipeline run, a service or any container", Args: cobra.ExactArgs(1)}
	c := ownerFlags(cmd)
	var follow bool
	var poll time.Duration
	var app appLogs
	cmd.Flags().StringVar(&app.last, "last", "1h", "of a service or container: how far back (15m, 24h, 7d)")
	cmd.Flags().StringVar(&app.search, "search", "", "of a service or container: only lines with this text")
	cmd.Flags().IntVar(&app.limit, "lines", 200, "of a service or container: at most this many lines, the latest")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing; for a run until it ends (fails if the run did not pass)")
	cmd.Flags().DurationVar(&poll, "poll", time.Second, "how often to ask for more output when following")
	_ = cmd.Flags().MarkHidden("poll")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if isApp(args[0]) {
			app.of, app.follow, app.poll = args[0], follow, 2*poll
			return app.print(cmd, c)
		}
		id := url.PathEscape(args[0])
		w := &stepWriter{out: cmd.OutOrStdout()}
		var after int64
		fetch := func() (int, error) {
			var chunks []struct {
				Seq  int64  `json:"seq"`
				Step string `json:"step"`
				Data []byte `json:"data"`
			}
			if err := c.call(cmd.Context(), "GET", "/v1/runs/"+id+"/logs?after="+strconv.FormatInt(after, 10), nil, &chunks); err != nil {
				return 0, err
			}
			for _, ch := range chunks {
				w.write(ch.Step, ch.Data)
				after = ch.Seq
			}
			return len(chunks), nil
		}
		for {
			n, err := fetch()
			if err != nil {
				return err
			}
			if !follow {
				return nil
			}
			if n > 0 {
				continue // there may be more right away
			}
			var r runRecord
			if err := c.call(cmd.Context(), "GET", "/v1/runs/"+id, nil, &r); err != nil {
				return err
			}
			if r.Status != "queued" && r.Status != "running" {
				// Output written just before the run ended.
				for {
					if n, err := fetch(); err != nil || n == 0 {
						break
					}
				}
				if r.Status != "passed" {
					return fmt.Errorf("run %s %s", r.ID, r.Status)
				}
				return nil
			}
			select {
			case <-cmd.Context().Done():
				return nil
			case <-time.After(poll):
			}
		}
	}
	return cmd
}

// stepWriter prefixes each line with its step.
type stepWriter struct {
	out     io.Writer
	midLine bool
	step    string
}

func (s *stepWriter) write(step string, data []byte) {
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if line == "" {
			continue
		}
		if !s.midLine || s.step != step {
			if s.midLine {
				_, _ = io.WriteString(s.out, "\n")
			}
			_, _ = fmt.Fprintf(s.out, "[%s] ", step)
		}
		_, _ = io.WriteString(s.out, line)
		s.midLine, s.step = !strings.HasSuffix(line, "\n"), step
	}
}
