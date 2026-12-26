package cli

import (
	"fmt"
	"net/url"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func newAdoptCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "adopt <project> <container>",
		Short: "Manage a running container Zyphron did not create, without ever restarting it",
		Long: `Adopt a running container (a database, an object store) into a project.

Zyphron never stops, restarts, recreates or removes an adopted container. It
connects it to the project's network (so the project's services and routes
reach it by name), sets its memory and CPU limits and restart policy live, and
reports when one of these does not apply, and when it
disappears or differs from what it ran when adopted (another image, env,
mounts or ports, or recreated outside Zyphron).`,
		Args: cobra.ExactArgs(2),
	}
	c := ownerFlags(cmd)
	var body struct {
		Name     string  `json:"name"`
		MemoryMB int     `json:"memory_mb,omitempty"`
		CPUs     float64 `json:"cpus,omitempty"`
		Restart  string  `json:"restart,omitempty"`
	}
	cmd.Flags().IntVar(&body.MemoryMB, "memory", 0, "memory limit in MB, set live (0: keep the container's own)")
	cmd.Flags().Float64Var(&body.CPUs, "cpus", 0, "CPU limit, set live (0: keep the container's own)")
	cmd.Flags().StringVar(&body.Restart, "restart", "", "restart policy to set: no, always, unless-stopped, on-failure (empty: keep it)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		body.Name = args[1]
		if err := c.call(cmd.Context(), "POST", "/v1/projects/"+url.PathEscape(args[0])+"/adopted", body, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Adopted %s into %s. Zyphron will never restart it; what it runs is recorded\n"+
			"at the agent's next pass (`zyphron adopted list %s`).\n", args[1], args[0], args[0])
		return nil
	}
	return cmd
}

func newAdoptedCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "adopted", Short: "List or forget adopted containers"}
	list := &cobra.Command{Use: "list <project>", Short: "List a project's adopted containers", Args: cobra.ExactArgs(1)}
	cl := ownerFlags(list)
	list.RunE = func(cmd *cobra.Command, args []string) error {
		var out struct {
			Adopted []plan.Adopted `json:"adopted"`
		}
		if err := cl.call(cmd.Context(), "GET", "/v1/projects/"+url.PathEscape(args[0])+"/adopted", nil, &out); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "NAME\tCONTAINER\tCOMPOSE\tMEMORY\tCPUS\tRESTART\tSPEC")
		for _, a := range out.Adopted {
			id, compose, spec := a.ID, "-", "waiting for the agent"
			if len(id) > 12 {
				id = id[:12]
			}
			if id == "" {
				id = "-"
			}
			if a.ComposeProject != "" {
				compose = a.ComposeProject + "/" + a.ComposeService
			}
			if a.Spec != nil {
				spec = "recorded (" + a.Spec.ImageID + ")"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%g\t%s\t%s\n", a.Name, id, compose, a.MemoryMB, a.CPUs, a.Restart, spec)
		}
		return tw.Flush()
	}
	forget := &cobra.Command{Use: "forget <project> <container>", Short: "Stop managing an adopted container (it keeps running untouched)",
		Args: cobra.ExactArgs(2)}
	cf := ownerFlags(forget)
	forget.RunE = func(cmd *cobra.Command, args []string) error {
		return cf.call(cmd.Context(), "DELETE", "/v1/projects/"+url.PathEscape(args[0])+"/adopted/"+url.PathEscape(args[1]), nil, nil)
	}
	cmd.AddCommand(list, forget)
	return cmd
}
