package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Channels a server can follow.
const (
	Stable = "stable" // releases
	Beta   = "beta"   // release candidates too
	Main   = "main"   // every push to main that passed all checks
)

// mainDir is the release that always holds the newest build of main.
const mainDir = "main-build"

// Build is one that can be installed.
type Build struct {
	Version string `json:"version"` // without a leading v
	Dir     string `json:"dir"`     // under the base URL
	Notes   string `json:"notes,omitempty"`
}

// Latest is the newest build on channel. GitHub is asked through its API; a
// mirror says it in <base>/channels.json: {"stable":"0.3.0","beta":"0.4.0-rc.1"}.
func (u *Upgrader) Latest(ctx context.Context, channel string) (Build, error) {
	base := strings.TrimSuffix(u.BaseURL, "/")
	repo := repoOf(base)
	if repo == "" {
		b, err := u.get(ctx, base+"/channels.json", 64<<10)
		if err != nil {
			return Build{}, err
		}
		var at map[string]string
		if err := json.Unmarshal(b, &at); err != nil {
			return Build{}, fmt.Errorf("%s/channels.json: %w", base, err)
		}
		v := strings.TrimPrefix(at[channel], "v")
		if _, _, ok := semver(v); !ok {
			return Build{}, fmt.Errorf("%s/channels.json names no version on %s", base, channel)
		}
		if channel == Main {
			return Build{Version: v, Dir: mainDir}, nil
		}
		return Build{Version: v, Dir: "v" + v}, nil
	}
	api := "https://api.github.com/repos/" + repo + "/releases"
	if u.API != "" {
		api = u.API
	}
	if channel == Main {
		b, err := u.get(ctx, base+"/"+mainDir+"/version.txt", 1<<10)
		if err != nil {
			return Build{}, err
		}
		v := strings.TrimSpace(string(b))
		if _, _, ok := semver(v); !ok {
			return Build{}, errors.New("the build of main has no version")
		}
		return Build{Version: v, Dir: mainDir, Notes: "https://github.com/" + repo + "/commits/main"}, nil
	}
	b, err := u.get(ctx, api+"?per_page=50", 8<<20)
	if err != nil {
		return Build{}, err
	}
	var list []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		URL        string `json:"html_url"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return Build{}, fmt.Errorf("list of releases: %w", err)
	}
	var best Build
	for _, r := range list {
		v, tagged := strings.CutPrefix(r.Tag, "v")
		_, pre, ok := semver(v)
		if !tagged || !ok || r.Draft || (r.Prerelease || pre) && channel != Beta {
			continue
		}
		if best.Version == "" || Older(best.Version, v) {
			best = Build{Version: v, Dir: r.Tag, Notes: r.URL}
		}
	}
	if best.Version == "" {
		return best, fmt.Errorf("there is no release on %s yet", channel)
	}
	return best, nil
}
