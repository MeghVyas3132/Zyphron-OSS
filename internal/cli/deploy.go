package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

const takeHelp = "take the address although something outside Zyphron, or a route of your own plan, uses it (an app being moved in)"

func newProjectsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "projects", Short: "Manage projects"}
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a project; it answers at <name>.<base domain> unless --address says otherwise",
		Args:  cobra.ExactArgs(1),
	}
	c := ownerFlags(create)
	var at string
	var take bool
	create.Flags().StringVar(&at, "address", "", "the label it answers at under the base domain (default: its name)")
	create.Flags().BoolVar(&take, "take", false, takeHelp)
	create.RunE = func(cmd *cobra.Command, args []string) error {
		var out struct {
			Host string `json:"host"`
		}
		body := map[string]any{"name": args[0]}
		if at != "" {
			body["subdomain"] = at
		}
		if take {
			body["take"] = true
		}
		if err := c.call(cmd.Context(), "POST", "/v1/projects", body, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "project %s created; it will answer at %s\n", args[0], out.Host)
		return err
	}
	addr := &cobra.Command{
		Use:   "address <project> <label>",
		Short: "Change the label a project answers at under the base domain",
		Long: `Change the label a project answers at under the base domain. It answers at the
new one at once and stops answering at the old one. Custom domains stay.`,
		Args: cobra.ExactArgs(2),
	}
	ca := ownerFlags(addr)
	var takeAddr bool
	addr.Flags().BoolVar(&takeAddr, "take", false, takeHelp)
	addr.RunE = func(cmd *cobra.Command, args []string) error {
		var out struct {
			Host string `json:"host"`
		}
		if err := ca.call(cmd.Context(), "PUT", "/v1/projects/"+args[0]+"/address", map[string]any{"subdomain": args[1], "take": takeAddr}, &out); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s answers at %s\n", args[0], out.Host)
		return err
	}
	cf := &cobra.Command{
		Use:   "cloudflare <project> on|off",
		Short: "Put a project behind Cloudflare's proxy, or take it out",
		Long: `Turn Cloudflare's proxy on or off for the project's DNS records (its name
and custom domains held in Cloudflare). While on, the domain checks accept
Cloudflare's addresses and Caddy takes the client's address from
CF-Connecting-IP, from Cloudflare only. Needs Cloudflare connected
(zyphron cloudflare connect).`,
		Args: cobra.ExactArgs(2),
	}
	cc := ownerFlags(cf)
	cf.RunE = func(cmd *cobra.Command, args []string) error {
		on := args[1] == "on"
		if !on && args[1] != "off" {
			return fmt.Errorf("want on or off, not %q", args[1])
		}
		var out struct {
			Changed []string `json:"changed"`
			Skipped []struct {
				Name string `json:"name"`
				Why  string `json:"why"`
			} `json:"skipped"`
		}
		if err := cc.call(cmd.Context(), "PUT", "/v1/projects/"+args[0]+"/cloudflare", map[string]bool{"proxied": on}, &out); err != nil {
			return err
		}
		w := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(w, "Cloudflare proxy %s for %s\n", args[1], args[0])
		for _, n := range out.Changed {
			_, _ = fmt.Fprintf(w, "  changed  %s\n", n)
		}
		for _, sk := range out.Skipped {
			_, _ = fmt.Fprintf(w, "  skipped  %s: %s\n", sk.Name, sk.Why)
		}
		return nil
	}
	del := newDeleteCmd("delete <project>", "Delete a project with its services, releases and domains",
		"Delete a project with its services, releases, variables and domains. The agent\nstops their containers. Volumes are kept, and so is what the activity feed says.",
		func(arg string) (string, error) {
			if arg == "" || strings.Contains(arg, "/") {
				return "", errors.New("give a project's name; services are deleted with `zyphron services delete`")
			}
			return "/v1/projects/" + arg, nil
		})
	sp := &cobra.Command{Use: "status-page <project> on|off", Args: cobra.ExactArgs(2),
		Short: "Show anyone whether the project's services answer, and when they did not"}
	sc := ownerFlags(sp)
	sp.RunE = func(cmd *cobra.Command, args []string) error {
		if args[1] != "on" && args[1] != "off" {
			return fmt.Errorf("want on or off, not %q", args[1])
		}
		var out struct {
			Path string `json:"path"`
		}
		if err := sc.call(cmd.Context(), "PUT", "/v1/projects/"+args[0]+"/status-page", map[string]bool{"on": args[1] == "on"}, &out); err != nil {
			return err
		}
		msg := "The status page is gone."
		if args[1] == "on" {
			msg = "Public at " + out.Path + " on the dashboard's address."
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), msg)
		return err
	}
	cmd.AddCommand(create, addr, cf, sp, del)
	return cmd
}

func newServicesCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "services", Short: "Manage services"}
	set := &cobra.Command{
		Use:   "set <project>/<service>",
		Short: "Create a service or change the settings given (others are kept)",
		Long: `Create a service or change the settings given; settings not given keep their value.
Port and replicas apply to the running version at once (a change must fit in the
server's memory), and so do header rules and redirects; the other settings apply with the next deploy.`,
		Args: cobra.ExactArgs(1),
	}
	c := ownerFlags(set)
	var (
		port, replicas, memory, maxMemory int
		maxReplicas                       int
		cpus, slo                         float64
		strategy, health, cmdl, command   string
		env, volumes, networks, crons     []string
		clear                             []string
		reqHeaders, respHeaders           []string
		redirects                         []string
		paths                             []string
		compress                          bool
		heal, requireTests                bool
	)
	f := set.Flags()
	f.IntVar(&port, "port", 0, "container port to route to (0: a worker, no route)")
	f.IntVar(&replicas, "replicas", 1, "replicas")
	f.IntVar(&maxReplicas, "max-replicas", 0, "add copies up to this many while their CPU is busy, and remove them after ten quiet minutes (0: never)")
	f.StringVar(&strategy, "strategy", "", "blue-green, canary, rolling or recreate (default: blue-green, rolling with replicas)")
	f.IntVar(&memory, "memory", 0, "memory limit in MB (default: the stack's: Node and Python 512, Go and static 256; else the server's)")
	f.IntVar(&maxMemory, "max-memory", 0, "how far the OOM rule may raise memory, in MB (default: 4x the limit, capped at the server's memory budget)")
	f.Float64Var(&cpus, "cpus", 0, "CPU limit (default: the stack's)")
	f.Float64Var(&slo, "slo", 0, "percent of requests to answer without a server error, 90 to 99.99: when too many fail in 30 days, releases go in steps, then wait (0: only measure)")
	f.StringVar(&health, "health-path", "", "HTTP path that answers 2xx when healthy")
	f.StringArrayVar(&env, "env", nil, "KEY=VALUE (repeatable)")
	f.StringVar(&cmdl, "release-command", "", "command run once before each release takes traffic, e.g. migrations")
	f.StringVar(&command, "command", "", "command the containers run instead of the image's")
	f.StringArrayVar(&volumes, "volume", nil, "SOURCE:TARGET[:ro], a named volume or host path (repeatable; replaces the list)")
	f.StringArrayVar(&networks, "network", nil, "a further network to join: an old Compose project's, or project:<name> to reach another project (repeatable; replaces the list)")
	f.StringArrayVar(&crons, "cron", nil, "NAME|SCHEDULE|COMMAND[|TIMEZONE], run in the stable version (repeatable; replaces the list)")
	f.BoolVar(&heal, "heal", true, "restart a copy that stops answering (false: only report it)")
	f.BoolVar(&requireTests, "require-tests", false, "deploy only commits whose tests pass")
	f.StringSliceVar(&clear, "clear", nil, "empty these: volumes, networks, cron, command, http (header rules, redirects, paths and compression)")
	f.StringArrayVar(&reqHeaders, "request-header", nil, `'NAME: VALUE' set on requests to the app, or -NAME to remove it; {client_ip}, {host} and {scheme} are filled in (repeatable). This and the next four replace all of the service's HTTP rules, at once`)
	f.StringArrayVar(&respHeaders, "response-header", nil, "'NAME: VALUE' set on the app's answers, or -NAME to remove it (repeatable)")
	f.StringArrayVar(&redirects, "redirect", nil, "'FROM TO [STATUS]', e.g. '/old/* /new/* 301' or 'www.example.com/* https://example.com/* 308' (default 302; repeatable)")
	f.StringArrayVar(&paths, "path", nil, "'PATH NAME:PORT [strip]' sends a path to another service (<project>-<service>) or adopted container, 'PATH STATUS' answers it, 'PATH header NAME: VALUE' sets a header on it; e.g. '/api/* shop-api:8080 strip', '/admin/* 404' (first match wins; repeatable)")
	f.BoolVar(&compress, "compress", false, "compress text answers the app did not")
	set.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		// Only the flags given: the server keeps every other setting.
		body := map[string]any{}
		for _, f := range []struct {
			flag, key string
			value     any
		}{
			{"port", "port", port}, {"replicas", "replicas", replicas}, {"max-replicas", "max_replicas", maxReplicas}, {"strategy", "strategy", strategy},
			{"memory", "memory_mb", memory}, {"max-memory", "max_memory_mb", maxMemory}, {"cpus", "cpus", cpus}, {"slo", "slo", slo}, {"health-path", "health_path", health},
		} {
			if cmd.Flags().Changed(f.flag) {
				body[f.key] = f.value
			}
		}
		if cmd.Flags().Changed("heal") {
			body["no_heal"] = !heal
		}
		if cmd.Flags().Changed("require-tests") {
			body["require_tests"] = requireTests
		}
		if len(env) > 0 {
			m := map[string]string{}
			for _, kv := range env {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--env %q: want KEY=VALUE", kv)
				}
				m[k] = v
			}
			body["env"] = m
		}
		if cmd.Flags().Changed("release-command") {
			if body["release_command"], err = plan.SplitCommand(cmdl); err != nil {
				return fmt.Errorf("--release-command: %w", err)
			}
		}
		if cmd.Flags().Changed("command") {
			if body["command"], err = plan.SplitCommand(command); err != nil {
				return fmt.Errorf("--command: %w", err)
			}
		}
		if len(volumes) > 0 {
			ms, err := plan.ParseMounts(volumes)
			if err != nil {
				return fmt.Errorf("--volume %w", err)
			}
			body["volumes"] = ms
		}
		if len(networks) > 0 {
			body["networks"] = networks
		}
		if len(crons) > 0 {
			var cs []plan.CronJob
			for _, c := range crons {
				parts := strings.Split(c, "|")
				if len(parts) < 3 || len(parts) > 4 {
					return fmt.Errorf("--cron %q: want NAME|SCHEDULE|COMMAND[|TIMEZONE]", c)
				}
				run, err := plan.SplitCommand(parts[2])
				if err != nil {
					return fmt.Errorf("--cron %q: %w", c, err)
				}
				j := plan.CronJob{Name: parts[0], Schedule: parts[1], Command: run}
				if len(parts) == 4 {
					j.Timezone = parts[3]
				}
				cs = append(cs, j)
			}
			body["cron"] = cs
		}
		rules, err := plan.ParseHTTPRules(reqHeaders, respHeaders, redirects, paths, compress)
		if err != nil {
			return err
		}
		if rules != nil {
			body["http"] = rules
		}
		for _, name := range clear {
			switch name {
			case "http":
				if rules != nil {
					return errors.New("--clear http and new HTTP rules exclude each other (new rules replace the old ones)")
				}
				body["http"] = nil
			case "volumes", "networks", "cron", "command":
				body[name] = []any{}
			default:
				return fmt.Errorf("--clear %q: volumes, networks, cron, command or http", name)
			}
		}
		var out struct{ Revision int64 }
		if err := c.call(cmd.Context(), "PUT", servicePath(project, service), body, &out); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "service %s/%s saved (plan revision %d)\n", project, service, out.Revision)
		return err
	}
	del := newDeleteCmd("delete <project>/<service>", "Delete a service with its releases, previews and domains",
		"Delete a service with its releases, previews, variables and domains. The agent\nstops its containers. Volumes are kept, and so is what the activity feed says.",
		func(arg string) (string, error) {
			project, service, err := target(arg)
			return servicePath(project, service), err
		})
	cmd.AddCommand(set, del)
	cmd.AddCommand(linkCommands()...)
	return cmd
}

func newDeployCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deploy <project>/<service>",
		Short: "Release an image: the agent shifts traffic, analyses it and rolls back on its own",
		Args:  cobra.ExactArgs(1),
	}
	c := ownerFlags(cmd)
	var image, strategy, override string
	var replace bool
	cmd.Flags().StringVar(&image, "image", "", "image to release")
	cmd.Flags().StringVar(&strategy, "strategy", "", "strategy for this release only")
	cmd.Flags().BoolVar(&replace, "replace", false, "replace a release still in progress")
	cmd.Flags().StringVar(&override, "override", "", "why to release although the error budget is spent (written in the feed)")
	_ = cmd.MarkFlagRequired("image")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		body := map[string]any{"image": image}
		if strategy != "" {
			body["strategy"] = strategy
		}
		if replace {
			body["replace"] = true
		}
		if override != "" {
			body["override"] = override
		}
		var out struct {
			Release  string
			Revision int64
		}
		if err := c.call(cmd.Context(), "POST", servicePath(project, service)+"/deploy", body, &out); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "release %s of %s/%s started (plan revision %d); follow it with: zyphron events --follow\n",
			out.Release, project, service, out.Revision)
		return err
	}
	return cmd
}

// newActionCmd is promote, pause, resume or abort.
func newActionCmd(action, short string) *cobra.Command {
	cmd := &cobra.Command{Use: action + " <project>/<service>", Short: short, Args: cobra.ExactArgs(1)}
	c := ownerFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		var out struct{ Release string }
		if err := c.call(cmd.Context(), "POST", servicePath(project, service)+"/"+action, nil, &out); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s sent for release %s of %s/%s\n", action, out.Release, project, service)
		return err
	}
	return cmd
}

func newRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollback <project>/<service> <release>",
		Short: "Release again an image that served before (replaces a release in progress)",
		Args:  cobra.ExactArgs(2),
	}
	c := ownerFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		project, service, err := target(args[0])
		if err != nil {
			return err
		}
		var out struct{ Release string }
		if err := c.call(cmd.Context(), "POST", servicePath(project, service)+"/rollback", map[string]string{"release": args[1]}, &out); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "rolling back %s/%s to the image of %s as release %s\n", project, service, args[1], out.Release)
		return err
	}
	return cmd
}

func releaseCommands() []*cobra.Command {
	return []*cobra.Command{
		newProjectsCmd(), newServicesCmd(), newDeployCmd(), newRollbackCmd(), newReleasesCmd(), newEventsCmd(),
		newActionCmd(plan.ActionPromote, "Send the release in progress to 100% now"),
		newActionCmd(plan.ActionPause, "Hold the release in progress at its current step"),
		newActionCmd(plan.ActionResume, "Continue a paused release"),
		newActionCmd(plan.ActionAbort, "Stop the release in progress and return all traffic to stable"),
	}
}
