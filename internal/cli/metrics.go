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

type metricValue struct {
	plan.MetricPoint
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
}

// size prints bytes in the units limits are set in: 1 MB is 1024 times 1024.
func size(b float64) string {
	for _, u := range []string{"B", "kB", "MB"} {
		if b < 1000 {
			return fmt.Sprintf("%.3g %s", b, u)
		}
		b /= 1024
	}
	return fmt.Sprintf("%.1f GB", b)
}

func newTopCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "top", Short: "What the server and every app use now", Args: cobra.NoArgs}
	c := ownerFlags(cmd)
	var asJSON bool
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		var raw json.RawMessage
		if err := c.call(cmd.Context(), "GET", "/v1/usage", nil, &raw); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		if asJSON {
			_, err := fmt.Fprintln(w, string(raw))
			return err
		}
		var ps []metricValue
		if err := json.Unmarshal(raw, &ps); err != nil {
			return err
		}
		if len(ps) == 0 {
			_, err := fmt.Fprintln(w, "Nothing measured in the last minutes. Is the agent running (zyphron status)?")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "WHAT\tCOPIES\tCPU\tMEMORY\tLIMIT\tREQUESTS/MIN\tERRORS\tP95")
		for _, p := range ps {
			name := strings.TrimPrefix(strings.TrimPrefix(p.Subject, "s/"), "c/")
			copies, limit, reqs, errs, p95 := "", "", "", "", ""
			if p.Copies > 0 {
				copies = fmt.Sprint(p.Copies)
			}
			if p.MemLimit > 0 {
				limit = size(float64(p.MemLimit))
			}
			if strings.HasPrefix(p.Subject, "s/") || p.Requests > 0 {
				reqs, errs = fmt.Sprint(p.Requests), fmt.Sprint(p.Errors)
				if p.Requests > 0 {
					p95 = fmt.Sprintf("%.0f ms", p.P95)
				}
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%.2f\t%s\t%s\t%s\t%s\t%s\n", name, copies, p.CPU, size(float64(p.Mem)), limit, reqs, errs, p95)
		}
		return tw.Flush()
	}
	return cmd
}

func newMetricsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "metrics [host | <project>/<service> | container:<name>]",
		Short: "What the server or an app used and served over time",
		Long: `What the server (the default), a service or any other container used and served.
A week is kept by the minute and a year by the hour.`,
		Args: cobra.MaximumNArgs(1),
	}
	c := ownerFlags(cmd)
	var last string
	var asJSON bool
	cmd.Flags().StringVar(&last, "last", "24h", "how far back: 90m, 24h, 7d")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		q := url.Values{"last": {last}}
		if len(args) == 1 {
			q.Set("of", args[0])
		}
		var raw json.RawMessage
		if err := c.call(cmd.Context(), "GET", "/v1/metrics?"+q.Encode(), nil, &raw); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		if asJSON {
			_, err := fmt.Fprintln(w, string(raw))
			return err
		}
		var m struct {
			Of       string
			From, To time.Time
			StepS    int `json:"step_s"`
			Points   []metricValue
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if len(m.Points) == 0 {
			_, err := fmt.Fprintf(w, "Nothing was measured for %s in that time.\n", m.Of)
			return err
		}
		printMetrics(w, m.Of, m.From, m.To, time.Duration(m.StepS)*time.Second, m.Points)
		return nil
	}
	return cmd
}

func printMetrics(w io.Writer, of string, from, to time.Time, step time.Duration, ps []metricValue) {
	n := int(to.Sub(from)/step) + 1
	_, _ = fmt.Fprintf(w, "%s, %s to %s, a mark every %s\n", of, from.Local().Format("2 Jan 15:04"), to.Local().Format("2 Jan 15:04"),
		time.Duration(max(1, (n+59)/60))*step)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "\t\tAVERAGE\tHIGHEST")
	one := func(metricValue) int { return 1 }
	// weigh is how much a step counts in the average.
	line := func(name string, val, top func(metricValue) float64, weigh func(metricValue) int, unit func(float64) string) {
		vals := make([]float64, n)
		for i := range vals {
			vals[i] = -1 // nothing measured
		}
		sum, high, weight := 0.0, 0.0, 0
		for _, p := range ps {
			v := val(p)
			if i := int(p.At.Sub(from) / step); i >= 0 && i < n {
				vals[i] = max(vals[i], v)
			}
			sum, high, weight = sum+v*float64(weigh(p)), max(high, top(p)), weight+weigh(p)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, spark(vals, 60), unit(sum/float64(weight)), unit(high))
	}
	perMin := func(v int) float64 { return float64(v) / step.Minutes() }
	line("CPU", func(p metricValue) float64 { return p.CPU }, func(p metricValue) float64 { return p.CPUMax }, one,
		func(v float64) string { return fmt.Sprintf("%.2f cores", v) })
	line("Memory", func(p metricValue) float64 { return float64(p.Mem) }, func(p metricValue) float64 { return float64(p.MemMax) }, one, size)
	reqs, restarts, oom := 0, 0, 0
	for _, p := range ps {
		reqs, restarts, oom = reqs+p.Requests, restarts+p.Restarts, oom+p.OOM
	}
	if reqs > 0 {
		count := func(v float64) string { return fmt.Sprintf("%.3g/min", v) }
		r := func(p metricValue) float64 { return perMin(p.Requests) }
		e := func(p metricValue) float64 { return perMin(p.Errors) }
		l := func(p metricValue) float64 { return p.P95 }
		line("Requests", r, r, one, count)
		line("Errors", e, e, one, count)
		// By requests: a step without any was not fast.
		line("P95", l, l, func(p metricValue) int { return p.Requests }, func(v float64) string { return fmt.Sprintf("%.0f ms", v) })
	}
	_ = tw.Flush()
	if restarts > 0 || oom > 0 {
		_, _ = fmt.Fprintf(w, "Restarts: %d. Processes killed for want of memory: %d.\n", restarts, oom)
	}
}

// spark draws values as at most width marks, each the highest of its share; a
// step without a reading is a space.
func spark(vals []float64, width int) string {
	per := max(1, (len(vals)+width-1)/width)
	var pts []float64
	top := 0.0
	for i := 0; i < len(vals); i += per {
		v := -1.0
		for _, x := range vals[i:min(i+per, len(vals))] {
			v = max(v, x)
		}
		pts, top = append(pts, v), max(top, v)
	}
	marks := []rune("▁▂▃▄▅▆▇█")
	var b strings.Builder
	for _, v := range pts {
		switch {
		case v < 0:
			b.WriteByte(' ')
		case top == 0:
			b.WriteRune(marks[0])
		default:
			b.WriteRune(marks[min(int(v/top*8), 7)])
		}
	}
	return b.String()
}
