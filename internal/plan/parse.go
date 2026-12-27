package plan

import (
	"fmt"
	"strconv"
	"strings"
)

// These read the notation people write settings in, on the command line and in
// the dashboard.

// ParseMounts reads SOURCE:TARGET[:ro] entries.
func ParseMounts(in []string) ([]Mount, error) {
	out := []Mount{}
	for _, v := range in {
		parts := strings.Split(v, ":")
		if len(parts) < 2 || len(parts) > 3 || (len(parts) == 3 && parts[2] != "ro") {
			return nil, fmt.Errorf("%q: want SOURCE:TARGET[:ro]", v)
		}
		out = append(out, Mount{Source: parts[0], Target: parts[1], ReadOnly: len(parts) == 3})
	}
	return out, nil
}

// String is the mount in the notation ParseMounts reads.
func (m Mount) String() string {
	if m.ReadOnly {
		return m.Source + ":" + m.Target + ":ro"
	}
	return m.Source + ":" + m.Target
}

// ParseHTTPRules reads header rules ('NAME: VALUE', or -NAME to remove one)
// and redirects ('FROM TO [STATUS]'); nil when there are none.
func ParseHTTPRules(request, response, redirects []string) (*HTTPRules, error) {
	if len(request)+len(response)+len(redirects) == 0 {
		return nil, nil
	}
	headers := func(what string, in []string) (map[string]string, error) {
		out := map[string]string{}
		for _, h := range in {
			if name, ok := strings.CutPrefix(h, "-"); ok && !strings.Contains(h, ":") {
				out[name] = ""
				continue
			}
			k, v, ok := strings.Cut(h, ":")
			if v = strings.TrimSpace(v); !ok || v == "" {
				return nil, fmt.Errorf("%s header %q: want 'NAME: VALUE', or -NAME to remove it", what, h)
			}
			out[strings.TrimSpace(k)] = v
		}
		return out, nil
	}
	var r HTTPRules
	var err error
	if r.RequestHeaders, err = headers("request", request); err != nil {
		return nil, err
	}
	if r.ResponseHeaders, err = headers("response", response); err != nil {
		return nil, err
	}
	for _, s := range redirects {
		f := strings.Fields(s)
		if len(f) != 2 && len(f) != 3 {
			return nil, fmt.Errorf("redirect %q: want 'FROM TO [STATUS]'", s)
		}
		rd := Redirect{From: f[0], To: f[1]}
		if len(f) == 3 {
			if rd.Status, err = strconv.Atoi(f[2]); err != nil {
				return nil, fmt.Errorf("redirect %q: status %q is not a number", s, f[2])
			}
		}
		r.Redirects = append(r.Redirects, rd)
	}
	return &r, r.Validate()
}

// SplitCommand splits a command into its arguments at spaces, as a shell
// would: quotes keep an argument together. No shell runs it: there are no
// variables, pipes or globs, unless the command itself is one (sh -c '...').
func SplitCommand(s string) ([]string, error) {
	out := []string{}
	var cur strings.Builder
	var quote rune
	in, esc := false, false
	for _, r := range s {
		switch {
		case esc:
			if quote == '"' && r != '"' && r != '\\' {
				cur.WriteRune('\\')
			}
			cur.WriteRune(r)
			esc = false
		case r == '\\' && quote != '\'':
			esc, in = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 || esc {
		return nil, fmt.Errorf("command %q: a quote is not closed", s)
	}
	if in {
		out = append(out, cur.String())
	}
	return out, nil
}

// JoinCommand writes args so that SplitCommand gives them back.
func JoinCommand(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\r\n'\"\\") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}
