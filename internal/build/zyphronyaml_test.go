package build

import (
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
