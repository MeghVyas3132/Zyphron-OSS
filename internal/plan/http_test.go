package plan

import "testing"

func TestHTTPRulesValidate(t *testing.T) {
	redirect := func(from, to string, status int) *HTTPRules {
		return &HTTPRules{Redirects: []Redirect{{From: from, To: to, Status: status}}}
	}
	for name, ok := range map[string]*HTTPRules{
		"none":     nil,
		"headers":  {RequestHeaders: map[string]string{"X-Real-IP": "{client_ip}", "Cf-Connecting-Ip": ""}, ResponseHeaders: map[string]string{"Report-To": `{"group":"a"}`}},
		"exact":    redirect("/old", "/new", 0),
		"tree":     redirect("/old/*", "/new/*", 301),
		"to one":   redirect("/old/*", "/", 308),
		"host":     redirect("www.example.com/*", "https://example.com/*", 308),
		"to query": redirect("/a", "https://example.com/?x=1", 302),
	} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, bad := range map[string]*HTTPRules{
		"header name":      {ResponseHeaders: map[string]string{"X Bad": "1"}},
		"header split":     {ResponseHeaders: map[string]string{"X-A": "1\r\nSet-Cookie: a=b"}},
		"framing":          {RequestHeaders: map[string]string{"content-length": "1"}},
		"no path":          redirect("www.example.com", "https://example.com", 0),
		"bad host":         redirect("WWW_x/*", "https://example.com/*", 0),
		"star inside":      redirect("/a/*/b", "/c", 0),
		"star only in to":  redirect("/a", "/b/*", 0),
		"placeholder":      redirect("/a", "/{env.SECRET}", 0),
		"other host":       redirect("/a", "//evil.example", 0),
		"open redirect":    redirect("/a/*", "/*", 0),
		"scheme":           redirect("/a", "javascript:alert(1)", 0),
		"status":           redirect("/a", "/b", 200),
		"query and a star": redirect("/a/*", "https://example.com/?q=/*", 0),
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
