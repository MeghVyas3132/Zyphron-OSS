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
	s, err := Detect(dir)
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
	_, err := Detect(dir)
	if err == nil || !strings.Contains(err.Error(), "line 5") || !strings.Contains(err.Error(), "replicaz") {
		t.Fatalf("err = %v", err)
	}
}

func TestZyphronYamlAutoBuildKeepsDetection(t *testing.T) {
	s, err := Detect(tree(t, map[string]string{
		"go.mod":       "module x\n\ngo 1.25\n",
		"main.go":      "package main\n",
		"zyphron.yaml": "services:\n  api:\n    port: 9000\n",
	}))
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
		s, err := Detect(dir)
		if err == nil || strings.Contains(string(s.Dockerfile), "s3cr3t") || strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("dockerfile %q: spec %q, err %v", df, s.Dockerfile, err)
		}
	}
	// A Dockerfile in the repository still works, also through an inside symlink.
	dir := tree(t, map[string]string{"zyphron.yaml": "services:\n  web:\n    build:\n      dockerfile: deploy/../docker/web.df\n",
		"docker/web.df": "FROM alpine:3.22\n"})
	if s, err := Detect(dir); err != nil || !strings.HasPrefix(string(s.Dockerfile), "FROM alpine") {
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
`})
	s, err := Detect(dir)
	if err != nil {
		t.Fatal(err)
	}
	w := strings.Join(s.Warnings, "\n")
	for _, key := range []string{"port", "health", "replicas", "release_command", "env", "python:3.13-alpine"} {
		if !strings.Contains(w, key) {
			t.Errorf("no warning names %q:\n%s", key, w)
		}
	}
	plain := tree(t, map[string]string{"Dockerfile": "FROM alpine:3.22\n", "zyphron.yaml": "services:\n  web:\n    build: {dockerfile: Dockerfile}\n"})
	if s, _ := Detect(plain); strings.Contains(strings.Join(s.Warnings, "\n"), "not applied") {
		t.Errorf("warned with nothing unapplied: %v", s.Warnings)
	}
}
