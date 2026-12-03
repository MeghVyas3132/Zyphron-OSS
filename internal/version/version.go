// Package version holds build information, set at link time with -ldflags.
package version

var (
	// Version is the release version, e.g. "0.1.0". "dev" for local builds.
	Version = "dev"
	// Commit is the git commit the binary was built from.
	Commit = "none"
)
