package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// composeSource is what an import reads from Docker.
type composeSource interface {
	List(ctx context.Context) ([]runtime.Observed, error)
	Inspect(ctx context.Context, ref string) (runtime.Inspected, error)
	ImageDefaults(ctx context.Context, image string) (runtime.ImageDefaults, error)
}

// composeDocker opens Docker (a variable so tests can use a fake).
var composeDocker = func() (composeSource, func(), error) {
	d, err := runtime.NewDocker()
	if err != nil {
		return nil, nil, err
	}
	return d, func() { _ = d.Close() }, nil
}

func newImportCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "import", Short: "Move existing apps into Zyphron"}
	c := &cobra.Command{
		Use:   "compose <compose-project>",
		Short: "Move a running Compose project into a Zyphron project (dry run unless --apply)",
		Long: `Read the running containers of a Compose project (run on the server: it needs
Docker) and propose how each moves into Zyphron:

  - stateless ones become services running the exact same image, with the env,
    command, volumes and networks they run with now, deployed next to the old
    container (which keeps serving until you move its hostname);
  - stateful ones (databases, object stores) are adopted: Zyphron never
    restarts them.

Nothing changes without --apply. Moving a hostname to the new service, then
stopping the old containers, is the next step (docs/MIGRATION.md).`,
		Args: cobra.ExactArgs(1),
	}
	api := ownerFlags(c)
	var into string
	var o compose.Overrides
	var apply bool
	c.Flags().StringVar(&into, "into", "", "Zyphron project to move it into (created if missing)")
	c.Flags().StringSliceVar(&o.Adopt, "adopt", nil, "adopt these Compose services or containers instead of moving them")
	c.Flags().StringSliceVar(&o.Service, "service", nil, "move these as services even though they look stateful")
	c.Flags().BoolVar(&apply, "apply", false, "make the changes (default: only show them)")
	_ = c.MarkFlagRequired("into")
	c.RunE = func(cmd *cobra.Command, args []string) error {
		src, done, err := composeDocker()
		if err != nil {
			return err
		}
		defer done()
		found, err := readCompose(cmd.Context(), src, args[0])
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return fmt.Errorf("no containers of Compose project %q", args[0])
		}
		p := compose.Propose(into, found, o)
		printProposal(cmd.OutOrStdout(), p)
		if !apply {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nThis was a dry run: --apply makes these changes.")
			return nil
		}
		return applyProposal(cmd.Context(), cmd.OutOrStdout(), api, p)
	}
	cmd.AddCommand(c, newArchiveCmd())
	return cmd
}

func newArchiveCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "archive <compose-project>",
		Short: "Move a migrated Compose project's directory aside, so docker compose cannot recreate it",
		Long: `Once every hostname of a Compose project is served by Zyphron and its old
stateless containers are stopped, move its directory aside: it becomes
<dir>.migrated-<date> with the compose files renamed *.migrated, and a README
takes its place. Refused while a container of the project that is not
adopted still runs.`,
		Args: cobra.ExactArgs(1),
	}
	api := ownerFlags(c)
	var into, dir string
	c.Flags().StringVar(&into, "into", "", "the Zyphron project it moved into (its adopted containers may keep running)")
	c.Flags().StringVar(&dir, "dir", "", "the Compose directory (default: from the containers' labels)")
	_ = c.MarkFlagRequired("into")
	c.RunE = func(cmd *cobra.Command, args []string) error {
		src, done, err := composeDocker()
		if err != nil {
			return err
		}
		defer done()
		var adopted struct {
			Adopted []plan.Adopted `json:"adopted"`
		}
		if err := api.call(cmd.Context(), "GET", "/v1/projects/"+url.PathEscape(into)+"/adopted", nil, &adopted); err != nil {
			return err
		}
		obs, err := src.List(cmd.Context())
		if err != nil {
			return err
		}
		var running []string
		for _, o := range obs {
			if o.Labels[compose.LabelProject] != args[0] {
				continue
			}
			if dir == "" {
				dir = o.Labels[compose.LabelWorkingDir]
			}
			if o.Running && !slices.ContainsFunc(adopted.Adopted, func(a plan.Adopted) bool { return a.Name == o.Name }) {
				running = append(running, o.Name)
			}
		}
		if len(running) > 0 {
			slices.Sort(running)
			return fmt.Errorf("still running and not adopted: %s; stop them once their hostnames are served by Zyphron", strings.Join(running, ", "))
		}
		if dir == "" {
			return fmt.Errorf("no container of %s names its directory: give --dir", args[0])
		}
		// Files under it must not vanish from a container still mounting them
		// (a moved service's config): those mounts move first.
		var users []string
		for _, o := range obs {
			in, err := src.Inspect(cmd.Context(), o.ID)
			if err != nil {
				return err
			}
			for _, m := range in.Mounts {
				source, _, _ := strings.Cut(m, ":")
				if source == dir || strings.HasPrefix(source, strings.TrimRight(dir, "/")+"/") {
					users = append(users, in.Name)
					break
				}
			}
		}
		if len(users) > 0 {
			slices.Sort(users)
			return fmt.Errorf("%s is still mounted by %s: move those files elsewhere (and the services' --volume) first", dir, strings.Join(users, ", "))
		}
		moved, err := compose.Archive(dir, args[0], time.Now())
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "moved %s to %s; a README is in its place\n", dir, moved)
		return nil
	}
	return c
}

func readCompose(ctx context.Context, src composeSource, project string) ([]compose.Found, error) {
	obs, err := src.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []compose.Found
	for _, o := range obs {
		if o.Labels[compose.LabelProject] != project || o.Labels[compose.LabelOneOff] == "True" {
			continue // another project, or a one-off `docker compose run`
		}
		in, err := src.Inspect(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		def, err := src.ImageDefaults(ctx, in.ImageID)
		if err != nil {
			return nil, err
		}
		out = append(out, compose.Found{Inspected: in, Image: def})
	}
	return out, nil
}

func printProposal(w io.Writer, p compose.Proposal) {
	for _, s := range p.Services {
		port := "a worker (no port)"
		if s.Port != 0 {
			port = fmt.Sprintf("port %d", s.Port)
		}
		_, _ = fmt.Fprintf(w, "%s -> service %s/%s, %s, image %s\n", s.Container, p.Project, s.Name, port, s.Image)
		if len(s.Command) > 0 {
			_, _ = fmt.Fprintf(w, "    command %q\n", s.Command)
		}
		for _, v := range s.Volumes {
			_, _ = fmt.Fprintf(w, "    volume %s -> %s\n", v.Source, v.Target)
		}
		if len(s.Networks) > 0 {
			_, _ = fmt.Fprintf(w, "    networks %s\n", strings.Join(s.Networks, ", "))
		}
		_, _ = fmt.Fprintf(w, "    %d env variables\n", len(s.Env))
	}
	for _, a := range p.Adopt {
		_, _ = fmt.Fprintf(w, "adopt %s into %s (%s): never restarted\n", a.Container, p.Project, a.Why)
	}
	if len(p.Notes) > 0 {
		_, _ = fmt.Fprintln(w, "\nBefore you apply:")
		for _, n := range p.Notes {
			_, _ = fmt.Fprintf(w, "  - %s\n", n)
		}
	}
}

// applyProposal creates the project, adopts first (services may reach the
// adopted containers on their networks), then sets and deploys each service.
func applyProposal(ctx context.Context, w io.Writer, api *ownerClient, p compose.Proposal) error {
	var se *serverError
	if err := api.call(ctx, "POST", "/v1/projects", map[string]string{"name": p.Project}, nil); err != nil &&
		(!errors.As(err, &se) || se.Code != http.StatusConflict) {
		return err
	}
	proj := "/v1/projects/" + url.PathEscape(p.Project)
	for _, a := range p.Adopt {
		if err := api.call(ctx, "POST", proj+"/adopted", map[string]string{"name": a.Container}, nil); err != nil &&
			(!errors.As(err, &se) || se.Code != http.StatusConflict) {
			return fmt.Errorf("adopt %s: %w", a.Container, err)
		}
		_, _ = fmt.Fprintf(w, "adopted %s\n", a.Container)
	}
	for _, s := range p.Services {
		body := struct {
			Port     int               `json:"port,omitempty"`
			Env      map[string]string `json:"env,omitempty"`
			Command  []string          `json:"command,omitempty"`
			Volumes  []plan.Mount      `json:"volumes,omitempty"`
			Networks []string          `json:"networks,omitempty"`
			MemoryMB int               `json:"memory_mb,omitempty"`
			CPUs     float64           `json:"cpus,omitempty"`
		}{s.Port, s.Env, s.Command, s.Volumes, s.Networks, s.MemoryMB, s.CPUs}
		svc := proj + "/services/" + url.PathEscape(s.Name)
		if err := api.call(ctx, "PUT", svc, body, nil); err != nil {
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
		if err := api.call(ctx, "POST", svc+"/deploy", map[string]string{"image": s.Image}, nil); err != nil {
			return fmt.Errorf("deploy %s: %w", s.Name, err)
		}
		_, _ = fmt.Fprintf(w, "deploying %s/%s next to %s\n", p.Project, s.Name, s.Container)
	}
	return nil
}

// SetComposeSource makes imports read src instead of the host's Docker (for
// tests whose containers carry their own scope); the returned func undoes it.
func SetComposeSource(src composeSource) (restore func()) {
	old := composeDocker
	composeDocker = func() (composeSource, func(), error) { return src, func() {}, nil }
	return func() { composeDocker = old }
}
