package cli

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

type domainOut struct {
	Host    string `json:"host"`
	Service string `json:"service"`
	Status  string `json:"status"`
	Why     string `json:"why"`
	Made    bool   `json:"record_made"`
	Note    string `json:"note"`
	Record  struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"record"`
}

func newDomainsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "domains", Short: "Serve a project on your own domains"}
	add := &cobra.Command{
		Use:   "add <project>[/<service>] <host>",
		Short: "Add a custom domain; it is routed once its DNS points at this server",
		Long: `Add a custom domain. Zyphron prints the DNS record to create and checks it
every minute; the domain is routed (and gets its certificate) only once it
points at this server. Without /<service> it serves the project's main service.`,
		Args: cobra.ExactArgs(2),
	}
	ca := ownerFlags(add)
	add.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, _ := strings.Cut(args[0], "/")
		if project == "" || strings.Contains(service, "/") {
			return errors.New("target must be <project> or <project>/<service>")
		}
		body := struct {
			Host    string `json:"host"`
			Service string `json:"service,omitempty"`
		}{args[1], service}
		var d domainOut
		if err := ca.call(cmd.Context(), "POST", "/v1/projects/"+url.PathEscape(project)+"/domains", body, &d); err != nil {
			return err
		}
		if d.Made {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: Zyphron made the record %s %s in Cloudflare.\n`zyphron domains list %s` shows when it is verified.\n",
				d.Host, d.Record.Type, d.Record.Value, project)
			return nil
		}
		if d.Note != "" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Note: %s\n\n", d.Note)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n\nCreate this DNS record at your DNS provider:\n\n  %s  %s  %s\n\n"+
			"Then `zyphron domains list %s` shows when it is verified.\n", d.Host, d.Status, d.Record.Type, d.Record.Name, d.Record.Value, project)
		return nil
	}
	list := &cobra.Command{Use: "list <project>", Short: "List a project's custom domains and their DNS status", Args: cobra.ExactArgs(1)}
	cl := ownerFlags(list)
	list.RunE = func(cmd *cobra.Command, args []string) error {
		var ds []domainOut
		if err := cl.call(cmd.Context(), "GET", "/v1/projects/"+url.PathEscape(args[0])+"/domains", nil, &ds); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "HOST\tSERVICE\tSTATUS\tRECORD\tWHY")
		for _, d := range ds {
			svc := d.Service
			if svc == "" {
				svc = "(main)"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s %s\t%s\n", d.Host, svc, d.Status, d.Record.Type, d.Record.Value, d.Why)
		}
		return tw.Flush()
	}
	remove := &cobra.Command{Use: "remove <project> <host>", Short: "Stop serving a custom domain", Args: cobra.ExactArgs(2)}
	cr := ownerFlags(remove)
	remove.RunE = func(cmd *cobra.Command, args []string) error {
		return cr.call(cmd.Context(), "DELETE", "/v1/projects/"+url.PathEscape(args[0])+"/domains/"+url.PathEscape(args[1]), nil, nil)
	}
	cmd.AddCommand(add, list, remove)
	return cmd
}
