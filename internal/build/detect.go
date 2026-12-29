// Package build decides how to build a repository (Detect) and builds it.
package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Spec kinds.
const (
	KindDockerfile = "dockerfile" // the repository's own Dockerfile
	KindGenerated  = "generated"  // a Dockerfile written by a framework rule
	KindRailpack   = "railpack"   // nothing matched: the Railpack frontend decides
)

// Pinned base images of generated Dockerfiles and test steps.
const (
	nodeImage   = "node:24.11-alpine3.22"
	bunImage    = "oven/bun:1.3-alpine"
	pythonImage = "python:3.13-slim-bookworm"
	nginxImage  = "nginx:1.29-alpine"
	alpineImage = "alpine:3.22"
	goDefault   = "1.27"
)

// Spec is how to build and test one service.
type Spec struct {
	Kind       string
	Framework  string // for generated specs: nextjs, nuxt, sveltekit, static, express, fastify, nestjs, bun, node, django, flask, fastapi, go
	Dockerfile []byte
	Context    string // build context, relative to the repository root
	Port       int    // 0: unknown
	Tests      [][]string
	TestImage  string
	Preview    PreviewConfig // zyphron.yaml's preview settings
	Warnings   []string
}

// Detect decides how to build service (its name in Zyphron) of the repository
// in dir: zyphron.yaml's build section, then a Dockerfile, then the framework
// rules, then Railpack.
func Detect(dir, service string) (Spec, error) {
	cfg, err := LoadConfig(dir)
	if err != nil {
		return Spec{}, err
	}
	var svc ServiceConfig
	if cfg != nil {
		if svc, err = cfg.service(service); err != nil {
			return Spec{}, err
		}
	}
	// A context of its own is where the service is: what it holds decides, and
	// the root only when it holds nothing known.
	at, sub := dir, ""
	if svc.Build.Context != "" {
		c, err := within(dir, svc.Build.Context)
		if err != nil {
			return Spec{}, err
		}
		if st, err := detectStack(c); st != nil || err != nil || exists(c, "Dockerfile") {
			at, sub = c, filepath.ToSlash(filepath.Clean(svc.Build.Context))
		}
	}
	stack, stackErr := detectStack(at)
	var s Spec
	switch df := svc.Build.Dockerfile; {
	case df != "":
		s, err = dockerfileSpec(dir, df)
	case exists(at, "Dockerfile"):
		s, err = dockerfileSpec(dir, path.Join(sub, "Dockerfile"))
	case stackErr != nil:
		err = stackErr
	case stack != nil:
		s = stack.spec
	default:
		s = Spec{Kind: KindRailpack, Context: ".",
			Warnings: []string{"no Dockerfile and no known framework: Railpack decides how to build; set the port in zyphron.yaml"}}
	}
	if err != nil {
		return Spec{}, err
	}
	switch {
	case stack != nil:
		s.Tests, s.TestImage = stack.spec.Tests, stack.spec.TestImage
		if sub != "" && sub != "." {
			// A job's working directory is where the whole checkout is mounted.
			for i, t := range s.Tests {
				s.Tests[i] = append([]string{"sh", "-c", `cd "$0" && exec "$@"`, sub}, t...)
			}
		}
	case stackErr != nil: // the Dockerfile decides the build, but the tests are not known
		s.Warnings = append(s.Warnings, "looking for tests: "+stackErr.Error())
	}
	if cfg != nil {
		s.Preview = cfg.Preview
	}
	if svc.Build.Context != "" {
		s.Context = filepath.ToSlash(filepath.Clean(svc.Build.Context))
	}
	if svc.Port != 0 {
		s.Port = svc.Port
	}
	if cfg != nil && len(cfg.Tests) > 0 {
		s.Tests, s.TestImage = nil, cfg.Tests[0].Image
		for _, t := range cfg.Tests {
			s.Tests = append(s.Tests, []string{"sh", "-c", t.Run})
		}
		if s.TestImage == "" && stack != nil {
			s.TestImage = stack.spec.TestImage
		}
	}
	if len(s.Tests) == 0 {
		s.Warnings = append(s.Warnings, "no tests found: add a test script or a tests section in zyphron.yaml")
	}
	if cfg != nil {
		s.Warnings = append(s.Warnings, unapplied(svc, cfg.Tests)...)
		if cfg.Preview.TTLHours != 0 {
			s.Warnings = append(s.Warnings, "zyphron.yaml: preview.ttl_hours not applied yet: a preview runs until its pull request "+
				"is closed or newer previews take its place")
		}
	}
	return s, nil
}

// unapplied names the zyphron.yaml settings that deploys do not apply yet, so
// nobody relies on one silently (a release_command that never runs).
func unapplied(svc ServiceConfig, tests []TestConfig) []string {
	var keys []string
	for _, k := range []struct {
		name string
		set  bool
	}{
		{"port", svc.Port != 0}, {"health", svc.Health != ""}, {"replicas", svc.Replicas != 0},
		{"resources", svc.Resources != (Resources{})}, {"strategy", svc.Strategy != ""},
		{"canary_steps", len(svc.CanarySteps) > 0}, {"release_command", len(svc.ReleaseCommand) > 0}, {"env", len(svc.Env) > 0},
	} {
		if k.set {
			keys = append(keys, k.name)
		}
	}
	var out []string
	if len(keys) > 0 {
		out = append(out, "zyphron.yaml: "+strings.Join(keys, ", ")+" not applied yet: the service keeps the settings "+
			"made with `zyphron services set` (and its environment)")
	}
	for _, t := range tests[min(1, len(tests)):] {
		if t.Image != "" && t.Image != tests[0].Image {
			out = append(out, fmt.Sprintf("zyphron.yaml: test %q runs in %s, the first test's image; its own image %s is not applied yet",
				t.Name, tests[0].Image, t.Image))
		}
	}
	return out
}

func dockerfileSpec(dir, name string) (Spec, error) {
	b, err := readIn(dir, name)
	if err != nil {
		return Spec{}, fmt.Errorf("dockerfile %s: %w", name, err)
	}
	return Spec{Kind: KindDockerfile, Dockerfile: b, Context: ".", Port: exposedPort(b)}, nil
}

type stack struct {
	spec   Spec
	serves bool // a package.json with a server, not only files for the browser
}

// detectStack applies the framework rules; nil when none matches. With an error
// it still has the tests, if those are known.
func detectStack(dir string) (*stack, error) {
	if !exists(dir, "package.json") {
		return detectBackend(dir)
	}
	node, err := detectNode(dir)
	if node != nil && node.serves {
		return node, nil
	}
	// Without a server it is often only the assets of a Go or Python app.
	if app, aerr := detectBackend(dir); app != nil || aerr != nil {
		if app != nil {
			app.spec.Warnings = append(app.spec.Warnings, "package.json is not built: it has no server, so it is taken for the assets of "+
				"this "+app.spec.Framework+" app; if they need a build step, add a Dockerfile")
		}
		return app, aerr
	}
	return node, err
}

func detectBackend(dir string) (*stack, error) {
	switch {
	case exists(dir, "go.mod"):
		return detectGo(dir)
	case exists(dir, "requirements.txt") || exists(dir, "pyproject.toml"):
		return detectPython(dir)
	}
	return nil, nil
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

func generatedSpec(framework string, port int, dockerfile string) Spec {
	return Spec{Kind: KindGenerated, Framework: framework, Port: port, Context: ".", Dockerfile: []byte(dockerfile)}
}

// quote renders an exec-form command: ["a", "b"].
func quote(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = strconv.Quote(a)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// ---- JavaScript ----

type packageJSON struct {
	Main            string            `json:"main"`
	Scripts         map[string]string `json:"scripts"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

type pm struct{ name, install, run string }

func packageManager(dir string) pm {
	switch {
	case exists(dir, "bun.lock") || exists(dir, "bun.lockb"):
		return pm{"bun", "bun install --frozen-lockfile", "bun run"}
	case exists(dir, "pnpm-lock.yaml"):
		return pm{"pnpm", "corepack enable && pnpm install --frozen-lockfile", "pnpm run"}
	case exists(dir, "yarn.lock"):
		install := "corepack enable && yarn install --frozen-lockfile"
		if exists(dir, ".yarnrc.yml") {
			install = "corepack enable && yarn install --immutable"
		}
		return pm{"yarn", install, "yarn run"}
	case exists(dir, "package-lock.json"):
		return pm{"npm", "npm ci", "npm run"}
	}
	return pm{"npm", "npm install", "npm run"}
}

const npmPlaceholderTest = `echo "Error: no test specified" && exit 1`

// staticSite is nginx's configuration for a built site, quoted for a shell. A
// path that is no file is the app's own route, which its index.html handles. A
// missing asset stays a 404: an old page asks for files a new build lacks.
const staticSite = `'server { listen 80; root /usr/share/nginx/html; ` +
	`location / { try_files $uri $uri/ /index.html; } location /assets/ { try_files $uri =404; } }'`

func detectNode(dir string) (*stack, error) {
	b, err := readIn(dir, "package.json")
	if err != nil {
		return nil, err
	}
	var pkg packageJSON
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, fmt.Errorf("package.json: %w", err)
	}
	has := func(dep string) bool {
		_, a := pkg.Dependencies[dep]
		_, b := pkg.DevDependencies[dep]
		return a || b
	}
	m := packageManager(dir)
	base, user := nodeImage, "node"
	if m.name == "bun" {
		base, user = bunImage, "bun"
	}
	script := func(name string) bool { _, ok := pkg.Scripts[name]; return ok }
	startScript := quote(append(strings.Fields(m.run), "start")...)
	entry := pkg.Main
	if entry == "" {
		entry = "index.js"
	}
	var framework, cmd string
	port := 3000
	switch {
	case has("next"):
		framework, cmd = "nextjs", quote("node_modules/.bin/next", "start", "-p", "3000")
	case has("nuxt"):
		framework, cmd = "nuxt", quote("node", ".output/server/index.mjs")
	case has("@sveltejs/kit"):
		framework, cmd = "sveltekit", quote("node", "build")
	case has("@nestjs/core"):
		framework, cmd = "nestjs", quote("node", "dist/main")
	case has("fastify"), has("express"):
		framework = "express"
		if has("fastify") {
			framework = "fastify"
		}
		cmd = quote("node", entry)
		if script("start") {
			cmd = startScript
		}
	case has("vite") && !script("start"):
		framework, port = "static", 80
	case m.name == "bun":
		framework, cmd = "bun", quote("bun", entry)
		if script("start") {
			cmd = startScript
		}
	case script("start"):
		framework, cmd = "node", startScript
	default:
		return nil, nil
	}
	var df strings.Builder
	// Corepack downloads pnpm and yarn. The version that built the app goes along
	// into the image, so a container starts without the internet.
	corepack := ""
	if m.name == "pnpm" || m.name == "yarn" {
		corepack = "ENV COREPACK_HOME=/opt/corepack\n"
	}
	fmt.Fprintf(&df, "# Generated by Zyphron (%s, %s).\nFROM %s AS build\nWORKDIR /app\n%sCOPY . .\nRUN %s\n", framework, m.name, base, corepack, m.install)
	if script("build") {
		fmt.Fprintf(&df, "RUN %s build\n", m.run)
	}
	if framework == "static" {
		fmt.Fprintf(&df, "\nFROM %s\nRUN printf '%%s\\n' %s > /etc/nginx/conf.d/default.conf\nCOPY --from=build /app/dist /usr/share/nginx/html\nEXPOSE 80\n",
			nginxImage, staticSite)
	} else {
		fmt.Fprintf(&df, "\nFROM %s\nWORKDIR /app\nENV NODE_ENV=production PORT=%d HOST=0.0.0.0\n", base, port)
		if corepack != "" {
			fmt.Fprintf(&df, "%sCOPY --from=build --chown=%s:%s /opt/corepack /opt/corepack\nRUN corepack enable\n", corepack, user, user)
		}
		fmt.Fprintf(&df, "COPY --from=build --chown=%s:%s /app /app\nUSER %s\nEXPOSE %d\nCMD %s\n", user, user, user, port, cmd)
	}
	s := generatedSpec(framework, port, df.String())
	if t := pkg.Scripts["test"]; t != "" && t != npmPlaceholderTest {
		s.Tests = [][]string{{"sh", "-c", m.install + " && " + m.run + " test"}}
		s.TestImage = base
	}
	return &stack{spec: s, serves: framework != "static" && (framework != "bun" || script("start"))}, nil
}

// ---- Python ----

func detectPython(dir string) (*stack, error) {
	var deps string
	for _, f := range []string{"requirements.txt", "pyproject.toml"} {
		b, err := readIn(dir, f)
		if err == nil {
			deps += strings.ToLower(string(b))
		}
	}
	install := "pip install --no-cache-dir -r requirements.txt"
	if !exists(dir, "requirements.txt") {
		install = "pip install --no-cache-dir ."
	}
	var framework string
	var cmd []string
	switch {
	case strings.Contains(deps, "django") && exists(dir, "manage.py"):
		mod, err := djangoProject(dir)
		if err != nil {
			return &stack{spec: pythonTested(dir, install, Spec{})}, err
		}
		framework, cmd = "django", []string{"gunicorn", "-b", "0.0.0.0:8000", mod + ".wsgi:application"}
	case strings.Contains(deps, "fastapi"):
		framework, cmd = "fastapi", []string{"uvicorn", pyApp(dir, "FastAPI(") + ":app", "--host", "0.0.0.0", "--port", "8000"}
	case strings.Contains(deps, "flask"):
		framework, cmd = "flask", []string{"gunicorn", "-b", "0.0.0.0:8000", pyApp(dir, "Flask(") + ":app"}
	default:
		return nil, nil
	}
	server := "gunicorn"
	if framework == "fastapi" {
		server = "uvicorn"
	}
	df := fmt.Sprintf(`# Generated by Zyphron (%s).
FROM %[2]s AS build
WORKDIR /app
RUN python -m venv /venv
ENV PATH=/venv/bin:$PATH
COPY . .
RUN %s
RUN pip install --no-cache-dir %s

FROM %[2]s
WORKDIR /app
ENV PATH=/venv/bin:$PATH PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
COPY --from=build /venv /venv
COPY . .
USER nobody
EXPOSE 8000
CMD %[5]s
`, framework, pythonImage, install, server, quote(cmd...))
	return &stack{spec: pythonTested(dir, install, generatedSpec(framework, 8000, df))}, nil
}

// pythonTested is s with the tests in dir, if it has any.
func pythonTested(dir, install string, s Spec) Spec {
	if pythonTests(dir) {
		s.Tests = [][]string{{"sh", "-c", install + " && pip install --no-cache-dir pytest && pytest"}}
		s.TestImage = pythonImage
	}
	return s
}

// djangoProject finds the package holding wsgi.py.
func djangoProject(dir string) (string, error) {
	matches, _ := filepath.Glob(filepath.Join(dir, "*", "wsgi.py"))
	if len(matches) == 0 {
		return "", errors.New("django: no <project>/wsgi.py next to manage.py")
	}
	sort.Strings(matches)
	return filepath.Base(filepath.Dir(matches[0])), nil
}

// pyApp finds the module that creates the app (app.py, main.py, wsgi.py, ...).
func pyApp(dir, marker string) string {
	for _, f := range []string{"app.py", "main.py", "wsgi.py", "server.py", "application.py"} {
		if b, err := readIn(dir, f); err == nil && strings.Contains(string(b), marker) {
			return strings.TrimSuffix(f, ".py")
		}
	}
	return "app"
}

func pythonTests(dir string) bool {
	if fi, err := os.Stat(filepath.Join(dir, "tests")); err == nil && fi.IsDir() {
		return true
	}
	m, _ := filepath.Glob(filepath.Join(dir, "test_*.py"))
	return len(m) > 0
}

// ---- Go ----

var goVersionRe = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)

func detectGo(dir string) (*stack, error) {
	b, err := readIn(dir, "go.mod")
	if err != nil {
		return nil, err
	}
	version := goDefault
	if m := goVersionRe.FindSubmatch(b); m != nil {
		version = string(m[1])
	}
	image := "golang:" + version + "-alpine"
	pkg := "."
	if !exists(dir, "main.go") {
		cmds, _ := filepath.Glob(filepath.Join(dir, "cmd", "*", "main.go"))
		if len(cmds) == 0 {
			return nil, nil // a library: nothing to run
		}
		sort.Strings(cmds)
		pkg = "./cmd/" + filepath.Base(filepath.Dir(cmds[0]))
	}
	df := fmt.Sprintf(`# Generated by Zyphron (go).
FROM %s AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/app %s

FROM %s
COPY --from=build /out/app /app
ENV PORT=8080
USER 65532
EXPOSE 8080
CMD ["/app"]
`, image, pkg, alpineImage)
	s := generatedSpec("go", 8080, df)
	if goTests(dir) {
		s.Tests, s.TestImage = [][]string{{"go", "test", "./..."}}, image
	}
	return &stack{spec: s}, nil
}

func goTests(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipAll
		}
		if d.IsDir() && (d.Name() == "vendor" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") && p != dir) {
			return filepath.SkipDir
		}
		if strings.HasSuffix(d.Name(), "_test.go") {
			found = true
		}
		return nil
	})
	return found
}

// maxRepoFile caps a file read for detection.
const maxRepoFile = 10 << 20

// readIn reads a repository file named by the repository (zyphron.yaml, a
// Dockerfile path) without leaving dir: no absolute paths, no "..", and no
// symlink out of the tree. The server runs as root, and build errors end up
// in GitHub check runs.
func readIn(dir, name string) ([]byte, error) {
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("%q is outside the repository", name)
	}
	f, err := os.OpenInRoot(dir, clean)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%q is outside the repository or unreadable", name)
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRepoFile+1))
	if err == nil && len(b) > maxRepoFile {
		return nil, fmt.Errorf("%q is larger than %d MB", name, maxRepoFile>>20)
	}
	return b, err
}
