package build

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// tree writes files (path -> content) into a fresh directory.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, body := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

var pinned = regexp.MustCompile(`(?m)^FROM [a-z0-9./-]+:[0-9]+\.[0-9]+[^ \n]*`)

// generated checks a generated spec: framework, port, multi-stage, pinned bases,
// and that the Dockerfile contains each of want.
func generated(t *testing.T, s Spec, framework string, port int, want ...string) {
	t.Helper()
	if s.Kind != KindGenerated || s.Framework != framework || s.Port != port || s.Context != "." {
		t.Fatalf("spec = %+v, want generated %s on %d", s, framework, port)
	}
	df := string(s.Dockerfile)
	froms := regexp.MustCompile(`(?m)^FROM .*$`).FindAllString(df, -1)
	if len(froms) < 2 {
		t.Fatalf("not multi-stage:\n%s", df)
	}
	for _, f := range froms {
		if !pinned.MatchString(f) {
			t.Fatalf("base image not pinned to a version: %q", f)
		}
	}
	for _, w := range want {
		if !strings.Contains(df, w) {
			t.Fatalf("Dockerfile lacks %q:\n%s", w, df)
		}
	}
}

func detect(t *testing.T, files map[string]string) Spec {
	t.Helper()
	s, err := Detect(tree(t, files), "web")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDetectNextJS(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json":      `{"scripts":{"build":"next build","start":"next start","test":"vitest run"},"dependencies":{"next":"15.0.0","react":"19"}}`,
		"package-lock.json": "{}",
	})
	generated(t, s, "nextjs", 3000, "npm ci", "npm run build", "EXPOSE 3000", "USER node")
	if !reflect.DeepEqual(s.Tests, [][]string{{"sh", "-c", "npm ci && npm run test"}}) || !strings.HasPrefix(s.TestImage, "node:") {
		t.Fatalf("tests = %v in %q", s.Tests, s.TestImage)
	}
}

func TestDetectNuxt(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json":   `{"scripts":{"build":"nuxt build"},"dependencies":{"nuxt":"3.12.0"}}`,
		"pnpm-lock.yaml": "lockfileVersion: 9",
	})
	generated(t, s, "nuxt", 3000, "pnpm install --frozen-lockfile", "pnpm run build", `".output/server/index.mjs"`)
}

func TestDetectSvelteKit(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"@sveltejs/kit":"2","@sveltejs/adapter-node":"5","vite":"5"}}`,
		"yarn.lock":    "",
	})
	generated(t, s, "sveltekit", 3000, "yarn install --frozen-lockfile", "yarn run build", `"node", "build"`)
}

func TestDetectVite(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"5"}}`,
	})
	generated(t, s, "static", 80, "npm install", "npm run build", "nginx", "/app/dist",
		"/etc/nginx/conf.d/default.conf", "try_files $uri $uri/ /index.html;") // a reload of one of the app's own routes
}

// pnpm and yarn are in the image: a container starts without the npm registry.
func TestDetectCarriesThePackageManager(t *testing.T) {
	for _, lock := range []string{"pnpm-lock.yaml", "yarn.lock"} {
		s := detect(t, map[string]string{"package.json": `{"scripts":{"start":"node a.js"},"dependencies":{"express":"4"}}`, lock: ""})
		build, final, _ := strings.Cut(string(s.Dockerfile), "\n\nFROM ")
		const home = "ENV COREPACK_HOME=/opt/corepack\n"
		if !strings.Contains(build, home) || !strings.Contains(final, home) ||
			!strings.Contains(final, "COPY --from=build --chown=node:node /opt/corepack /opt/corepack\n") {
			t.Errorf("%s:\n%s", lock, s.Dockerfile)
		}
	}
	if s := detect(t, map[string]string{"package.json": `{"scripts":{"start":"node a.js"}}`}); strings.Contains(string(s.Dockerfile), "corepack") {
		t.Errorf("npm:\n%s", s.Dockerfile)
	}
}

func TestDetectExpress(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"scripts":{"start":"node server.js","test":"echo \"Error: no test specified\" && exit 1"},"dependencies":{"express":"4"}}`,
	})
	generated(t, s, "express", 3000, `"npm", "run", "start"`)
	if len(s.Tests) != 0 {
		t.Fatalf("npm's placeholder test script is not a test: %v", s.Tests)
	}
}

func TestDetectFastify(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"main":"app.js","dependencies":{"fastify":"5"}}`,
	})
	generated(t, s, "fastify", 3000, `"node", "app.js"`)
}

func TestDetectNestJS(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"scripts":{"build":"nest build"},"dependencies":{"@nestjs/core":"10","express":"4"}}`,
	})
	generated(t, s, "nestjs", 3000, "npm run build", `"node", "dist/main"`)
}

func TestDetectBun(t *testing.T) {
	s := detect(t, map[string]string{
		"package.json": `{"scripts":{"start":"bun run index.ts","test":"bun test"}}`,
		"bun.lock":     "{}",
		"index.ts":     "Bun.serve({port: 3000, fetch() { return new Response('hi') }})",
	})
	generated(t, s, "bun", 3000, "oven/bun:", "bun install --frozen-lockfile", `"bun", "run", "start"`, "USER bun")
	if !strings.HasPrefix(s.TestImage, "oven/bun:") {
		t.Fatalf("test image %q", s.TestImage)
	}
}

func TestDetectDjango(t *testing.T) {
	s := detect(t, map[string]string{
		"requirements.txt":   "Django==5.1\ngunicorn==23.0\n",
		"manage.py":          "",
		"mysite/wsgi.py":     "application = None",
		"mysite/__init__.py": "",
		"tests/test_x.py":    "def test_x(): pass",
	})
	generated(t, s, "django", 8000, "pip install --no-cache-dir -r requirements.txt", `"mysite.wsgi:application"`, "/venv")
	if len(s.Tests) != 1 || !strings.Contains(s.Tests[0][2], "pytest") || !strings.HasPrefix(s.TestImage, "python:") {
		t.Fatalf("tests = %v in %q", s.Tests, s.TestImage)
	}
}

func TestDetectFlask(t *testing.T) {
	s := detect(t, map[string]string{
		"requirements.txt": "flask\n",
		"app.py":           "from flask import Flask\napp = Flask(__name__)\n",
	})
	generated(t, s, "flask", 8000, "gunicorn", `"app:app"`)
}

func TestDetectFastAPI(t *testing.T) {
	s := detect(t, map[string]string{
		"pyproject.toml": "[project]\nname='x'\ndependencies=['fastapi', 'uvicorn']\n",
		"main.py":        "from fastapi import FastAPI\napp = FastAPI()\n",
	})
	generated(t, s, "fastapi", 8000, "pip install --no-cache-dir .", `"uvicorn", "main:app"`)
}

func TestDetectGo(t *testing.T) {
	s := detect(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.25.3\n",
		"cmd/api/main.go": "package main\nfunc main() {}\n",
		"x_test.go":       "package app\n",
	})
	generated(t, s, "go", 8080, "golang:1.25-alpine", "./cmd/api", "CGO_ENABLED=0", "alpine:3.22", "USER 65532")
	if !reflect.DeepEqual(s.Tests, [][]string{{"go", "test", "./..."}}) || s.TestImage != "golang:1.25-alpine" {
		t.Fatalf("tests = %v in %q", s.Tests, s.TestImage)
	}
}

func TestDetectDockerfile(t *testing.T) {
	df := "FROM scratch\nEXPOSE 9090\nCOPY app /app\n"
	s := detect(t, map[string]string{
		"Dockerfile": df,
		"go.mod":     "module x\n\ngo 1.25\n",
		"main.go":    "package main\n",
		"a_test.go":  "package main\n",
	})
	if s.Kind != KindDockerfile || string(s.Dockerfile) != df || s.Port != 9090 || s.Context != "." {
		t.Fatalf("spec = %+v", s)
	}
	if len(s.Tests) != 1 || s.Tests[0][0] != "go" {
		t.Fatalf("the stack's tests still run with a Dockerfile: %v", s.Tests)
	}
}

func TestDetectFallsBackToRailpack(t *testing.T) {
	s := detect(t, map[string]string{"Gemfile": "source 'https://rubygems.org'\n"})
	if s.Kind != KindRailpack || len(s.Dockerfile) != 0 {
		t.Fatalf("spec = %+v", s)
	}
}

func TestNoTestsWarns(t *testing.T) {
	s := detect(t, map[string]string{"package.json": `{"scripts":{"start":"node a.js"},"dependencies":{"express":"4"}}`})
	if len(s.Tests) != 0 || !slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "no tests") }) {
		t.Fatalf("tests %v, warnings %v", s.Tests, s.Warnings)
	}
}

// What detection cannot work out does not matter when the repository says how
// it is built, but its tests still run.
func TestDockerfileNeedsNoFrameworkRule(t *testing.T) {
	files := map[string]string{"requirements.txt": "django\n", "manage.py": "", "src/mysite/wsgi.py": "", "tests/test_x.py": ""}
	if _, err := Detect(tree(t, files), "web"); err == nil || !strings.Contains(err.Error(), "wsgi.py") {
		t.Fatalf("without a Dockerfile: %v", err)
	}
	files["Dockerfile"] = "FROM python:3.13-slim\n"
	if s := detect(t, files); s.Kind != KindDockerfile || len(s.Tests) != 1 {
		t.Fatalf("%+v", s)
	}
	s := detect(t, map[string]string{"Dockerfile": "FROM node:24\n", "package.json": "{"})
	if s.Kind != KindDockerfile || !strings.Contains(strings.Join(s.Warnings, "\n"), "package.json") {
		t.Fatalf("%+v", s)
	}
}

// A package.json that only builds assets does not make a Go or Python app a
// Node one.
func TestPackageJSONForAssets(t *testing.T) {
	const tailwind = `{"scripts":{"build":"tailwindcss -o x.css"},"devDependencies":{"tailwindcss":"4"}}`
	const vite = `{"scripts":{"build":"vite build","test":"vitest"},"devDependencies":{"vite":"5"}}`
	for _, pkg := range []string{tailwind, vite} {
		s := detect(t, map[string]string{"package.json": pkg, "requirements.txt": "django\n", "manage.py": "", "mysite/wsgi.py": ""})
		if s.Framework != "django" || !strings.Contains(strings.Join(s.Warnings, "\n"), "package.json is not built") {
			t.Errorf("%s: %+v", pkg, s)
		}
		s = detect(t, map[string]string{"package.json": pkg, "go.mod": "module x\n", "main.go": "package main\n", "x_test.go": "package main\n",
			"Dockerfile": "FROM scratch\n"})
		if len(s.Tests) != 1 || s.Tests[0][0] != "go" {
			t.Errorf("%s: %+v", pkg, s)
		}
	}
	s := detect(t, map[string]string{"package.json": `{"dependencies":{"next":"15"}}`, "go.mod": "module x\n", "main.go": "package main\n"})
	if s.Framework != "nextjs" {
		t.Errorf("%+v", s)
	}
}

// This repository deploys itself with its own Dockerfile, not a generated one.
func TestZyphronItself(t *testing.T) {
	s, err := Detect("../..", "server")
	if err != nil || !strings.Contains(string(s.Dockerfile), "ENTRYPOINT [\"/zyphron\", \"server\"]") {
		t.Fatalf("%v: %s", err, s.Dockerfile)
	}
}
