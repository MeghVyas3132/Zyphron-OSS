package build

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestZyphronYamlOverridesDetection(t *testing.T) {
	dir := tree(t, map[string]string{
		"package.json":          `{"scripts":{"start":"node a.js","test":"jest"},"dependencies":{"express":"4"}}`,
		"app/index.html":        "",
		"deploy/web.Dockerfile": "FROM node:24.11-alpine3.22\nEXPOSE 3000\n",
		"zyphron.yaml": `name: shop
services:
  web:
    build:
      dockerfile: deploy/web.Dockerfile
      context: app
    port: 4000
    health: /healthz
    replicas: 2
    resources: {memory_mb: 512, cpus: 1.5}
    strategy: canary
    canary_steps: [10, 50, 100]
    release_command: [bin/migrate, up]
    env:
      LOG_LEVEL: debug
      DATABASE_URL: ${secret:DATABASE_URL}
tests:
  - name: unit
    image: node:24.11-alpine3.22
    run: npm ci && npm run test:unit
preview:
  enabled: true
  ttl_hours: 48
  env:
    DATABASE_URL: ${secret:PREVIEW_DATABASE_URL}
`,
	})
	s, err := Detect(dir, "web")
	if err != nil {
		t.Fatal(err)
	}
	if s.Kind != KindDockerfile || !strings.HasPrefix(string(s.Dockerfile), "FROM node") || s.Context != "app" || s.Port != 4000 {
		t.Fatalf("spec = %+v", s)
	}
	if !s.Preview.On() || s.Preview.Env["DATABASE_URL"] != "${secret:PREVIEW_DATABASE_URL}" {
		t.Fatalf("preview settings = %+v", s.Preview)
	}
	if !reflect.DeepEqual(s.Tests, [][]string{{"sh", "-c", "npm ci && npm run test:unit"}}) || s.TestImage != "node:24.11-alpine3.22" {
		t.Fatalf("tests = %v in %q", s.Tests, s.TestImage)
	}
	cfg, err := LoadConfig(dir)
	if err != nil || cfg == nil {
		t.Fatal(err)
	}
	web := cfg.Services["web"]
	if cfg.Name != "shop" || web.Health != "/healthz" || web.Replicas != 2 || web.Resources.MemoryMB != 512 ||
		web.Strategy != "canary" || !slices.Equal(web.CanarySteps, []int{10, 50, 100}) ||
		web.Env["DATABASE_URL"] != "${secret:DATABASE_URL}" || !cfg.Preview.On() || cfg.Preview.TTLHours != 48 {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestZyphronYamlUnknownKeyNamesLine(t *testing.T) {
	dir := tree(t, map[string]string{"zyphron.yaml": "name: shop\nservices:\n  web:\n    port: 80\n    replicaz: 2\n"})
	_, err := Detect(dir, "web")
	if err == nil || !strings.Contains(err.Error(), "line 5") || !strings.Contains(err.Error(), "replicaz") {
		t.Fatalf("err = %v", err)
	}
}

func TestZyphronYamlAutoBuildKeepsDetection(t *testing.T) {
	s, err := Detect(tree(t, map[string]string{
		"go.mod":       "module x\n\ngo 1.25\n",
		"main.go":      "package main\n",
		"zyphron.yaml": "services:\n  api:\n    port: 9000\n",
	}), "web")
	if err != nil {
		t.Fatal(err)
	}
	if s.Kind != KindGenerated || s.Framework != "go" || s.Port != 9000 {
		t.Fatalf("spec = %+v", s)
	}
}

// Previews are on unless zyphron.yaml turns them off.
func TestPreviewOnByDefault(t *testing.T) {
	if !(PreviewConfig{}).On() {
		t.Fatal("previews off without settings")
	}
	off := false
	if (PreviewConfig{Enabled: &off}).On() {
		t.Fatal("enabled: false ignored")
	}
}

// A Dockerfile path in zyphron.yaml is read only from inside the checkout:
// the server runs as root, and a build error shows the file's first line in
// a GitHub check run.
func TestDockerfileOutsideCheckoutRefused(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "master.key")
	for _, f := range []string{secret, filepath.Join(outside, "Dockerfile")} {
		if err := os.WriteFile(f, []byte("s3cr3t\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, df := range []string{"../../../../../../../.." + secret, secret, "sub/../../x", "link/Dockerfile"} {
		dir := tree(t, map[string]string{"zyphron.yaml": "services:\n  web:\n    build:\n      dockerfile: " + df + "\n"})
		if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		s, err := Detect(dir, "web")
		if err == nil || strings.Contains(string(s.Dockerfile), "s3cr3t") || strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("dockerfile %q: spec %q, err %v", df, s.Dockerfile, err)
		}
	}
	// A Dockerfile in the repository still works, also through an inside symlink.
	dir := tree(t, map[string]string{"zyphron.yaml": "services:\n  web:\n    build:\n      dockerfile: deploy/../docker/web.df\n",
		"docker/web.df": "FROM alpine:3.22\n"})
	if s, err := Detect(dir, "web"); err != nil || !strings.HasPrefix(string(s.Dockerfile), "FROM alpine") {
		t.Fatalf("inside: %q, %v", s.Dockerfile, err)
	}
}

// Settings zyphron.yaml accepts but builds do not apply yet are named in a
// warning, never silently dropped (a release_command that never runs would
// deploy code without its migration).
func TestUnappliedSettingsWarn(t *testing.T) {
	dir := tree(t, map[string]string{
		"Dockerfile": "FROM alpine:3.22\nEXPOSE 80\n",
		"zyphron.yaml": `services:
  web:
    port: 80
    health: /healthz
    replicas: 2
    release_command: [./migrate]
    env: {A: "1"}
tests:
  - {name: a, image: node:24-alpine, run: "true"}
  - {name: b, image: python:3.13-alpine, run: "true"}
preview: {ttl_hours: 24}
`})
	s, err := Detect(dir, "web")
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(s.Warnings, "\n")
	for _, key := range []string{"port", "health", "replicas", "release_command", "env", "python:3.13-alpine", "ttl_hours"} {
		if !strings.Contains(w, key) {
			t.Errorf("no warning names %q:\n%s", key, w)
		}
	}
	plain := tree(t, map[string]string{"Dockerfile": "FROM alpine:3.22\n", "zyphron.yaml": "services:\n  web:\n    build: {dockerfile: Dockerfile}\n"})
	if s, _ := Detect(plain, "web"); strings.Contains(strings.Join(s.Warnings, "\n"), "not applied") {
		t.Errorf("warned with nothing unapplied: %v", s.Warnings)
	}
}

// Each service of a monorepo is built from its own section: another's image
// must never go online in its place.
func TestZyphronYamlPicksTheServiceByName(t *testing.T) {
	dir := tree(t, map[string]string{
		"web/Dockerfile": "FROM alpine:3.22\nCMD web\n",
		"api/Dockerfile": "FROM alpine:3.22\nCMD api\n",
		"zyphron.yaml": `services:
  web: {build: {dockerfile: web/Dockerfile}, port: 3000}
  api: {build: {dockerfile: api/Dockerfile}, port: 8080}
`})
	s, err := Detect(dir, "api")
	if err != nil || s.Port != 8080 || !strings.Contains(string(s.Dockerfile), "CMD api") {
		t.Fatalf("%+v, %v", s, err)
	}
	if s, err = Detect(dir, "worker"); err == nil || !strings.Contains(err.Error(), "api, web") {
		t.Fatalf("a service the file does not name: %+v, %v", s, err)
	}
}

func TestBuildContextDecidesWhatIsBuilt(t *testing.T) {
	yaml := "services: {web: {build: {context: app}}}\n"
	s := detect(t, map[string]string{"zyphron.yaml": yaml, "app/Dockerfile": "FROM alpine:3.22\nEXPOSE 81\n", "Dockerfile": "FROM scratch\n",
		"app/go.mod": "module x\n", "app/main.go": "package main\n", "app/a_test.go": "package main\n"})
	if s.Kind != KindDockerfile || s.Port != 81 || s.Context != "app" ||
		!reflect.DeepEqual(s.Tests, [][]string{{"sh", "-c", `cd "$0" && exec "$@"`, "app", "go", "test", "./..."}}) {
		t.Fatalf("%+v", s)
	}
	s = detect(t, map[string]string{"zyphron.yaml": yaml, "app/package.json": `{"scripts":{"start":"node a.js"},"dependencies":{"express":"4"}}`})
	if s.Framework != "express" || s.Context != "app" {
		t.Fatalf("%+v", s)
	}
	// The root's Dockerfile, with a context that says nothing.
	s = detect(t, map[string]string{"zyphron.yaml": yaml, "Dockerfile": "FROM alpine:3.22\nEXPOSE 82\n", "app/x": ""})
	if s.Port != 82 || s.Context != "app" {
		t.Fatalf("%+v", s)
	}
	for _, c := range []string{"../x", "/etc", "none"} {
		if _, err := Detect(tree(t, map[string]string{"zyphron.yaml": "services: {web: {build: {context: " + c + "}}}\n"}), "web"); err == nil {
			t.Errorf("context %s accepted", c)
		}
	}
}
