package plan

import (
	"strings"
	"testing"
)

func TestParsePathRule(t *testing.T) {
	for _, in := range []string{"/api/* shop-api:8080 strip", "/api/* shop-api:8080", "/admin* 404", "/a/* header Cache-Control: max-age=1, x"} {
		got, err := ParsePathRule("  " + in + " ")
		if err != nil || got.String() != in {
			t.Errorf("%q: %+v %v", in, got, err)
		}
		if err := (&HTTPRules{Paths: []PathRule{got}}).Validate(); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
	for _, in := range []string{"", "/a", "/a ", "/a b", "/a b:x", "/a b:1 c", "/a b:1 strip x", "/a header", "/a header : x"} {
		if p, err := ParsePathRule(in); err == nil {
			t.Errorf("%q read as %+v", in, p)
		}
	}
}

func TestPathRuleRefused(t *testing.T) {
	for _, in := range []string{"a 404", "/a*b 404", "/{x} 404", "//a 404", "/a 200", "/a 600", "/a x:0", "/a x:70000", "/a ../x:80",
		"/a x:80 strip", "/* x:80 strip", "/api* x:80 strip", "/a header X:", "/a header Connection: close", "/a header B d: x"} {
		if _, err := ParseHTTPRules(nil, nil, nil, []string{in}, false); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestCompressAlone(t *testing.T) {
	if r, err := ParseHTTPRules(nil, nil, nil, nil, true); err != nil || r == nil || !r.Compress {
		t.Fatalf("%+v %v", r, err)
	}
	if r, err := ParseHTTPRules(nil, nil, nil, nil, false); err != nil || r != nil {
		t.Fatalf("no rules: %+v %v", r, err)
	}
}

func TestPathToUnknownService(t *testing.T) {
	p := Plan{Containers: []Container{{Service: "web", Name: "web", Image: "x"}},
		Routes: []Route{{Hosts: []string{"a.example.com"}, Upstreams: []Upstream{{Service: "web", Port: 80, Weight: 1}},
			HTTP: &HTTPRules{Paths: []PathRule{{Path: "/api/*", Service: "nope", Port: 80}}}}}}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("%v", err)
	}
	p.Routes[0].HTTP.Paths[0].Service = "web"
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}
