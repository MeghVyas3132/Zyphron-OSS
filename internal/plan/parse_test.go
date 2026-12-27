package plan

import (
	"slices"
	"testing"
)

func TestSplitCommand(t *testing.T) {
	for in, want := range map[string][]string{
		"":                               {},
		"  app  serve ":                  {"app", "serve"},
		`sh -c "a && b" ''`:              {"sh", "-c", "a && b", ""},
		`sh -c 'echo "$X" \n'`:           {"sh", "-c", `echo "$X" \n`},
		`a\ b "c\"d" "e\nf" pre'fix ed'`: {"a b", `c"d`, `e\nf`, "prefix ed"},
	} {
		got, err := SplitCommand(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{`a "b`, `a 'b`, `a \`} {
		if _, err := SplitCommand(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func FuzzCommandRoundTrip(f *testing.F) {
	f.Add("a", "it's", ` "\ `)
	f.Fuzz(func(t *testing.T, a, b, c string) {
		for _, s := range []string{a, b, c} {
			if string([]rune(s)) != s {
				t.Skip("not UTF-8")
			}
		}
		in := []string{a, b, c}
		got, err := SplitCommand(JoinCommand(in))
		if err != nil || !slices.Equal(got, in) {
			t.Fatalf("%q became %q (%v)", in, got, err)
		}
	})
}

func TestParseMounts(t *testing.T) {
	got, err := ParseMounts([]string{"data:/data", "/etc/x:/x:ro"})
	if err != nil || len(got) != 2 || got[0].String() != "data:/data" || got[1].String() != "/etc/x:/x:ro" || !got[1].ReadOnly {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"data", "a:b:rw", "a:b:ro:c"} {
		if _, err := ParseMounts([]string{bad}); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
