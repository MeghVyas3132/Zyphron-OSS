package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

func newGitHubCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "github", Short: "Connect Zyphron to GitHub"}
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Create Zyphron's GitHub App (prints a link to open in a browser)",
		Long: `Create Zyphron's GitHub App. Open the printed link (valid for an hour) in a
browser signed in to GitHub: it creates a private app with read access to code
and write access to checks, deployments and pull request comments, then hands
its credentials back to the server, which stores them encrypted.
The server must be reachable from GitHub at the dashboard's address.`,
		Args: cobra.NoArgs,
	}
	c := ownerFlags(setup)
	var org string
	setup.Flags().StringVar(&org, "org", "", "create the app in this GitHub organization instead of your account")
	setup.RunE = func(cmd *cobra.Command, _ []string) error {
		var out struct {
			SetupURL string `json:"setup_url"`
		}
		if err := c.call(cmd.Context(), "GET", "/v1/github/manifest", nil, &out); err != nil {
			return err
		}
		link := out.SetupURL
		if org != "" {
			link += "&org=" + org
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Open this link in a browser signed in to GitHub (valid for an hour):\n\n  %s\n\n"+
			"Then install the app on your repositories and link a service:\n  zyphron services link <project>/<service> --repo owner/name\n", link)
		return nil
	}
	cmd.AddCommand(setup)
	return cmd
}

// linkCommands are `services link` and `services unlink`.
func linkCommands() []*cobra.Command {
	link := &cobra.Command{
		Use:   "link <project>/<service>",
		Short: "Build and deploy a service from a GitHub repository on every push to its branch",
		Args:  cobra.ExactArgs(1),
	}
	c := ownerFlags(link)
	var repo, branch string
	link.Flags().StringVar(&repo, "repo", "", "GitHub repository, owner/name (required)")
	link.Flags().StringVar(&branch, "branch", "main", "deploy branch: a push to it starts a run")
	link.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		if repo == "" {
			return errors.New("--repo is required")
		}
		if err := c.call(cmd.Context(), "PUT", servicePath(project, service)+"/repo", map[string]string{"repo": repo, "branch": branch}, nil); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s/%s is built from %s; a push to %s deploys it\n", project, service, repo, branch)
		return nil
	}
	unlink := &cobra.Command{Use: "unlink <project>/<service>", Short: "Stop building a service from its repository", Args: cobra.ExactArgs(1)}
	uc := ownerFlags(unlink)
	unlink.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		return uc.call(cmd.Context(), "PUT", servicePath(project, service)+"/repo", map[string]string{"repo": "", "branch": ""}, nil)
	}
	return []*cobra.Command{link, unlink}
}
