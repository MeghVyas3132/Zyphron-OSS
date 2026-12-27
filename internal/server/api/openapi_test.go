package api

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// docs/openapi.yaml lists exactly the routes the server has, with the token
// each takes, and the settings a service has.
func TestOpenAPIMatchesTheRoutes(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	route := regexp.MustCompile(`mux\.Handle(?:Func)?\("([A-Z]+) ([^"]+)", (?:s\.auth\("(\w+)")?`)
	var code []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range route.FindAllStringSubmatch(string(b), -1) {
			code = append(code, m[1]+" "+m[2]+" "+m[3])
		}
	}
	b, err := os.ReadFile("../../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]map[string]yaml.Node `yaml:"paths"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]yaml.Node `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var listed []string
	for path, ops := range doc.Paths {
		for method, op := range ops {
			if method == "parameters" {
				continue
			}
			var o struct {
				Token string `yaml:"x-token"`
			}
			if err := op.Decode(&o); err != nil {
				t.Fatal(err)
			}
			listed = append(listed, strings.ToUpper(method)+" "+path+" "+o.Token)
		}
	}
	slices.Sort(code)
	slices.Sort(listed)
	for _, r := range code {
		if !slices.Contains(listed, r) {
			t.Errorf("docs/openapi.yaml lacks %q", r)
		}
	}
	for _, r := range listed {
		if !slices.Contains(code, r) {
			t.Errorf("docs/openapi.yaml lists %q, which the server does not have", r)
		}
	}
	src, _ := os.ReadFile("projects.go")
	fields := regexp.MustCompile(`"(\w+)": +&cfg\.`).FindAllStringSubmatch(string(src), -1)
	if len(fields) < 10 {
		t.Fatalf("found %d service settings", len(fields))
	}
	for _, f := range fields {
		if _, ok := doc.Components.Schemas["ServiceSettings"].Properties[f[1]]; !ok {
			t.Errorf("docs/openapi.yaml lacks the service setting %q", f[1])
		}
	}
}
