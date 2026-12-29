package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

type cloudflareOut struct {
	Connected  bool   `json:"connected"`
	Domain     string `json:"domain"`
	OnHost     bool   `json:"on_host"`
	Wildcard   string `json:"wildcard"`
	WildcardOK bool   `json:"wildcard_ok"`
	Problem    string `json:"problem"`
}

func (o cloudflareOut) print(w io.Writer) {
	if !o.Connected {
		_, _ = fmt.Fprintln(w, "Cloudflare is not connected.")
		return
	}
	from := ""
	if o.OnHost {
		from = " (with the token of `zyphron dns set`)"
	}
	_, _ = fmt.Fprintf(w, "Connected to Cloudflare for %s%s.\n", o.Domain, from)
	switch {
	case o.Problem != "":
		_, _ = fmt.Fprintf(w, "Cloudflare cannot be asked now: %s\n", o.Problem)
	case o.WildcardOK:
		_, _ = fmt.Fprintf(w, "*.%s points here (%s): every new app has an address at once.\n", o.Domain, o.Wildcard)
	case o.Wildcard == "":
		_, _ = fmt.Fprintf(w, "*.%s has no DNS record: connect again to make it.\n", o.Domain)
	default:
		_, _ = fmt.Fprintf(w, "*.%s points somewhere else (%s).\n", o.Domain, o.Wildcard)
	}
}

func newCloudflareCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "cloudflare", Short: "Connect Cloudflare, so apps get addresses and certificates by themselves"}
	var tokenFile string
	connect := &cobra.Command{
		Use:   "connect --api-token-file <file>",
		Short: "Connect Cloudflare with an API token",
		Long: `Connect Cloudflare with an API token that may edit the DNS records of the base
domain's zone and nothing else (permission: Zone, DNS, Edit). Zyphron makes one
record, *.<base domain>, for this server, and one certificate for it. It never
changes a record it did not make. --api-token-file - reads the token from stdin.`,
		Args: cobra.NoArgs,
	}
	connect.Flags().StringVar(&tokenFile, "api-token-file", "", "file holding the token (- for stdin)")
	cc := ownerFlags(connect)
	connect.RunE = func(cmd *cobra.Command, _ []string) error {
		if tokenFile == "" {
			return errors.New("--api-token-file is required")
		}
		var b []byte
		var err error
		if tokenFile == "-" {
			b, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4<<10))
		} else {
			b, err = os.ReadFile(tokenFile) //nolint:gosec // an owner-given path
		}
		if err != nil {
			return err
		}
		var out cloudflareOut
		if err := cc.call(cmd.Context(), "PUT", "/v1/cloudflare", map[string]string{"token": strings.TrimSpace(string(b))}, &out); err != nil {
			return err
		}
		out.print(cmd.OutOrStdout())
		return nil
	}
	status := &cobra.Command{Use: "status", Short: "Show the connection and where the wildcard record points", Args: cobra.NoArgs}
	cs := ownerFlags(status)
	status.RunE = func(cmd *cobra.Command, _ []string) error {
		var out cloudflareOut
		if err := cs.call(cmd.Context(), "GET", "/v1/cloudflare", nil, &out); err != nil {
			return err
		}
		out.print(cmd.OutOrStdout())
		return nil
	}
	disconnect := &cobra.Command{Use: "disconnect", Short: "Forget the token; DNS records stay, and names get certificates one by one", Args: cobra.NoArgs}
	cd := ownerFlags(disconnect)
	disconnect.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := cd.call(cmd.Context(), "DELETE", "/v1/cloudflare", nil, nil); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Disconnected. The DNS records stay as they are.")
		return err
	}
	cmd.AddCommand(connect, status, disconnect)
	return cmd
}

func newAppsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "apps", Short: "Put a repository online in one step"}
	var branch, project, service, at, health string
	var port int
	var take bool
	create := &cobra.Command{
		Use:   "create <owner/repo>",
		Short: "Create an app from a GitHub repository and deploy it",
		Long: `Create a project at an address, with a service that builds the repository, and
start its first run. The address defaults to the repository's name, the branch
to its default branch, and the port to the one the build finds.`,
		Args: cobra.ExactArgs(1),
	}
	f := create.Flags()
	f.StringVar(&at, "address", "", "the label it answers at under the base domain (default: the repository's name)")
	f.StringVar(&branch, "branch", "", "the branch that deploys (default: the repository's)")
	f.StringVar(&project, "project", "", "the project's name (default: the repository's)")
	f.StringVar(&service, "service", "web", "the service's name")
	f.IntVar(&port, "port", 0, "the port the app listens on (default: found by the build)")
	f.StringVar(&health, "health-path", "", "HTTP path that answers 2xx when healthy")
	f.BoolVar(&take, "take", false, takeHelp)
	c := ownerFlags(create)
	create.RunE = func(cmd *cobra.Command, args []string) error {
		var out struct {
			Project string `json:"project"`
			Host    string `json:"host"`
			Run     string `json:"run"`
		}
		if err := c.call(cmd.Context(), "POST", "/v1/apps", map[string]any{"repo": args[0], "branch": branch, "project": project,
			"service": service, "subdomain": at, "port": port, "health_path": health, "take": take}, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s is being built. It will answer at https://%s\nFollow it: zyphron logs %s --follow\n", out.Project, out.Host, out.Run)
		return err
	}
	cmd.AddCommand(create)
	return cmd
}
