package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func newProjectsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "projects", Short: "Manage projects"}
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a project (its name becomes <name>.<base domain>)",
		Args:  cobra.ExactArgs(1),
	}
	c := ownerFlags(create)
	create.RunE = func(cmd *cobra.Command, args []string) error {
		if err := c.call(cmd.Context(), "POST", "/v1/projects", map[string]string{"name": args[0]}, nil); err != nil {
			return err
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "project %s created\n", args[0])
		return err
	}
	cf := &cobra.Command{
		Use:   "cloudflare <project> on|off",
		Short: "Put a project behind Cloudflare's proxy, or take it out",
		Long: `Turn Cloudflare's proxy on or off for the project's DNS records (its name
and custom domains held in Cloudflare). While on, the domain checks accept
Cloudflare's addresses and Caddy takes the client's address from
CF-Connecting-IP, from Cloudflare only. Needs a Cloudflare token
(zyphron dns set cloudflare).`,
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
	cmd.AddCommand(create, cf)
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
		cpus                              float64
		strategy, health, cmdl, command   string
		env, volumes, networks, crons     []string
		clear                             []string
		reqHeaders, respHeaders           []string
		redirects                         []string
	)
	f := set.Flags()
	f.IntVar(&port, "port", 0, "container port to route to (0: a worker, no route)")
	f.IntVar(&replicas, "replicas", 1, "replicas")
	f.StringVar(&strategy, "strategy", "", "blue-green, canary, rolling or recreate (default: blue-green, rolling with replicas)")
	f.IntVar(&memory, "memory", 0, "memory limit in MB (default: the stack's: Node and Python 512, Go and static 256; else the server's)")
	f.IntVar(&maxMemory, "max-memory", 0, "how far the OOM rule may raise memory, in MB (default: 4x the limit, capped at the server's memory budget)")
	f.Float64Var(&cpus, "cpus", 0, "CPU limit (default: the stack's)")
	f.StringVar(&health, "health-path", "", "HTTP path that answers 2xx when healthy")
	f.StringArrayVar(&env, "env", nil, "KEY=VALUE (repeatable)")
	f.StringVar(&cmdl, "release-command", "", "command run once before each release takes traffic, e.g. migrations")
	f.StringVar(&command, "command", "", "command the containers run instead of the image's")
	f.StringArrayVar(&volumes, "volume", nil, "SOURCE:TARGET[:ro], a named volume or host path (repeatable; replaces the list)")
	f.StringArrayVar(&networks, "network", nil, "a further network to join: an old Compose project's, or project:<name> to reach another project (repeatable; replaces the list)")
	f.StringArrayVar(&crons, "cron", nil, "NAME|SCHEDULE|COMMAND[|TIMEZONE], run in the stable version (repeatable; replaces the list)")
	f.StringSliceVar(&clear, "clear", nil, "empty these: volumes, networks, cron, command, http (header rules and redirects)")
	f.StringArrayVar(&reqHeaders, "request-header", nil, `'NAME: VALUE' set on requests to the app, or -NAME to remove it; {client_ip}, {host} and {scheme} are filled in (repeatable). This and the next two replace all of the service's HTTP rules, at once`)
	f.StringArrayVar(&respHeaders, "response-header", nil, "'NAME: VALUE' set on the app's answers, or -NAME to remove it (repeatable)")
	f.StringArrayVar(&redirects, "redirect", nil, "'FROM TO [STATUS]', e.g. '/old/* /new/* 301' or 'www.example.com/* https://example.com/* 308' (default 302; repeatable)")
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
			{"port", "port", port}, {"replicas", "replicas", replicas}, {"strategy", "strategy", strategy},
			{"memory", "memory_mb", memory}, {"max-memory", "max_memory_mb", maxMemory}, {"cpus", "cpus", cpus}, {"health-path", "health_path", health},
		} {
			if cmd.Flags().Changed(f.flag) {
				body[f.key] = f.value
			}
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
			body["release_command"] = strings.Fields(cmdl)
		}
		if cmd.Flags().Changed("command") {
			body["command"] = strings.Fields(command)
		}
		if len(volumes) > 0 {
			var ms []plan.Mount
			for _, v := range volumes {
				parts := strings.Split(v, ":")
				if len(parts) < 2 || len(parts) > 3 || (len(parts) == 3 && parts[2] != "ro") {
					return fmt.Errorf("--volume %q: want SOURCE:TARGET[:ro]", v)
				}
				ms = append(ms, plan.Mount{Source: parts[0], Target: parts[1], ReadOnly: len(parts) == 3})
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
				j := plan.CronJob{Name: parts[0], Schedule: parts[1], Command: strings.Fields(parts[2])}
				if len(parts) == 4 {
					j.Timezone = parts[3]
				}
				cs = append(cs, j)
			}
			body["cron"] = cs
		}
		rules, err := httpRules(reqHeaders, respHeaders, redirects)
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
	cmd.AddCommand(set)
	cmd.AddCommand(linkCommands()...)
	return cmd
}

// httpRules reads the header and redirect flags; nil when none was given.
func httpRules(request, response, redirects []string) (*plan.HTTPRules, error) {
	if len(request)+len(response)+len(redirects) == 0 {
		return nil, nil
	}
	headers := func(flag string, in []string) (map[string]string, error) {
		out := map[string]string{}
		for _, h := range in {
			if name, ok := strings.CutPrefix(h, "-"); ok && !strings.Contains(h, ":") {
				out[name] = ""
				continue
			}
			k, v, ok := strings.Cut(h, ":")
			if v = strings.TrimSpace(v); !ok || v == "" {
				return nil, fmt.Errorf("--%s %q: want 'NAME: VALUE', or -NAME to remove it", flag, h)
			}
			out[k] = v
		}
		return out, nil
	}
	var r plan.HTTPRules
	var err error
	if r.RequestHeaders, err = headers("request-header", request); err != nil {
		return nil, err
	}
	if r.ResponseHeaders, err = headers("response-header", response); err != nil {
		return nil, err
	}
	for _, s := range redirects {
		f := strings.Fields(s)
		if len(f) != 2 && len(f) != 3 {
			return nil, fmt.Errorf("--redirect %q: want 'FROM TO [STATUS]'", s)
		}
		rd := plan.Redirect{From: f[0], To: f[1]}
		if len(f) == 3 {
			if rd.Status, err = strconv.Atoi(f[2]); err != nil {
				return nil, fmt.Errorf("--redirect %q: status %q is not a number", s, f[2])
			}
		}
		r.Redirects = append(r.Redirects, rd)
	}
	return &r, r.Validate()
}

func newDeployCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deploy <project>/<service>",
		Short: "Release an image: the agent shifts traffic, analyses it and rolls back on its own",
		Args:  cobra.ExactArgs(1),
	}
	c := ownerFlags(cmd)
	var image, strategy string
	var replace bool
	cmd.Flags().StringVar(&image, "image", "", "image to release")
	cmd.Flags().StringVar(&strategy, "strategy", "", "strategy for this release only")
	cmd.Flags().BoolVar(&replace, "replace", false, "replace a release still in progress")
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
