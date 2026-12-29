package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func newMonitoringCmd() *cobra.Command {
	type state struct {
		On       bool   `json:"on"`
		URL      string `json:"url"`
		State    string `json:"state"`
		Why      string `json:"why"`
		KeepDays int    `json:"keep_days"`
		NeedsMB  int    `json:"needs_mb"`
	}
	tell := func(cmd *cobra.Command, s state) error {
		if !s.On {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "Off. Turn it on with: zyphron monitoring on (it needs %d MB of memory to spare)\n", s.NeedsMB)
			return err
		}
		why := ""
		if s.Why != "" {
			why = " (" + s.Why + ")"
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s. Grafana is at %s; log in as admin with what `zyphron monitoring password` prints. Metrics and logs are kept %d days, traces 3.\n",
			s.State, why, s.URL, s.KeepDays)
		return err
	}
	root := &cobra.Command{Use: "monitoring", Args: cobra.NoArgs, Short: "Grafana with metrics, logs and traces of every app, run by Zyphron"}
	rc := ownerFlags(root)
	root.RunE = func(cmd *cobra.Command, _ []string) error {
		var s state
		if err := rc.call(cmd.Context(), "GET", "/v1/monitoring", nil, &s); err != nil {
			return err
		}
		return tell(cmd, s)
	}
	on := &cobra.Command{Use: "on", Args: cobra.NoArgs, Short: "Install and start it, or change how long it keeps things"}
	oc := ownerFlags(on)
	days := on.Flags().Int("keep-days", 0, "how long metrics and logs are kept, 1 to 90 (default: as before, or 14)")
	on.RunE = func(cmd *cobra.Command, _ []string) error {
		var s state
		if err := oc.call(cmd.Context(), "PUT", "/v1/monitoring", map[string]any{"on": true, "keep_days": *days}, &s); err != nil {
			return err
		}
		return tell(cmd, s)
	}
	off := &cobra.Command{Use: "off", Args: cobra.NoArgs, Short: "Stop it; what it kept stays on the disk"}
	fc := ownerFlags(off)
	off.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := fc.call(cmd.Context(), "PUT", "/v1/monitoring", map[string]any{"on": false}, nil); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Off. What it kept is still on the disk.")
		return err
	}
	pw := &cobra.Command{Use: "password", Args: cobra.NoArgs, Short: "Print Grafana's password"}
	pc := ownerFlags(pw)
	pw.RunE = func(cmd *cobra.Command, _ []string) error {
		var out struct {
			Password string `json:"password"`
		}
		if err := pc.call(cmd.Context(), "GET", "/v1/monitoring/password", nil, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), out.Password)
		return err
	}
	root.AddCommand(on, off, pw)
	return root
}
