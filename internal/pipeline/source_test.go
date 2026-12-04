package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepo(t *testing.T, dir string) string {
	t.Helper()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "one")
	return run("rev-parse", "HEAD")
}

func TestLocalSourceChecksOutACommit(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "shop")
	if err := os.Mkdir(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	head := gitRepo(t, repo)
	src := LocalSource{Root: root}
	dir := t.TempDir()
	sha, err := src.Fetch(context.Background(), Request{Repo: repo, Ref: "main"}, dir)
	if err != nil || sha != head {
		t.Fatalf("sha %q, %v; want %s", sha, err, head)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "app.txt")); err != nil || string(b) != "v1\n" {
		t.Fatalf("checkout: %q, %v", b, err)
	}
	for name, req := range map[string]Request{
		"repo outside the root": {Repo: t.TempDir(), Ref: "main"},
		"option as ref":         {Repo: repo, Ref: "--output=/tmp/x"},
		"unknown ref":           {Repo: repo, Ref: "nope"},
		"no repo":               {Ref: "main"},
	} {
		if _, err := src.Fetch(context.Background(), req, t.TempDir()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := (LocalSource{}).Fetch(context.Background(), Request{Repo: repo, Ref: "main"}, t.TempDir()); err == nil {
		t.Error("local checkouts allowed without a root")
	}
}

type namedSource string

func (n namedSource) Fetch(context.Context, Request, string) (string, error) { return string(n), nil }

func TestSourcesRouteByRepo(t *testing.T) {
	s := Sources{Local: namedSource("local"), GitHub: namedSource("github")}
	for repo, want := range map[string]string{"/srv/git/shop": "local", "acme/shop": "github"} {
		if got, err := s.Fetch(context.Background(), Request{Repo: repo}, ""); err != nil || got != want {
			t.Fatalf("%s: %q, %v", repo, got, err)
		}
	}
	if _, err := s.Fetch(context.Background(), Request{}, ""); err == nil {
		t.Fatal("a run without a repository fetched something")
	}
	if _, err := (Sources{Local: namedSource("local")}).Fetch(context.Background(), Request{Repo: "acme/shop"}, ""); err == nil {
		t.Fatal("a GitHub repository fetched without GitHub")
	}
}
