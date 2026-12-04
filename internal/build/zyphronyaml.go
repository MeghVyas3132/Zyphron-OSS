package build

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

// ConfigFile is the repository's own settings file.
const ConfigFile = "zyphron.yaml"

// Config is zyphron.yaml. Unknown keys are an error.
type Config struct {
	Name     string                   `yaml:"name"`
	Services map[string]ServiceConfig `yaml:"services"`
	Tests    []TestConfig             `yaml:"tests"`
	Preview  PreviewConfig            `yaml:"preview"`
}

// ServiceConfig is one service in zyphron.yaml.
type ServiceConfig struct {
	Build          BuildConfig       `yaml:"build"`
	Port           int               `yaml:"port"`
	Health         string            `yaml:"health"`
	Replicas       int               `yaml:"replicas"`
	Resources      Resources         `yaml:"resources"`
	Strategy       string            `yaml:"strategy"`
	CanarySteps    []int             `yaml:"canary_steps"`
	ReleaseCommand []string          `yaml:"release_command"`
	Env            map[string]string `yaml:"env"` // values may be ${secret:NAME}
}

// BuildConfig says how to build a service; empty means detect.
type BuildConfig struct {
	Dockerfile string `yaml:"dockerfile"`
	Context    string `yaml:"context"`
}

// Resources are a service's limits.
type Resources struct {
	MemoryMB int     `yaml:"memory_mb"`
	CPUs     float64 `yaml:"cpus"`
}

// TestConfig is one test step: a shell command in an image.
type TestConfig struct {
	Name  string `yaml:"name"`
	Image string `yaml:"image"`
	Run   string `yaml:"run"`
}

// PreviewConfig controls pull-request previews.
type PreviewConfig struct {
	Enabled  *bool             `yaml:"enabled"` // nil: on
	TTLHours int               `yaml:"ttl_hours"`
	Env      map[string]string `yaml:"env"` // overrides the service's env in previews
}

// On reports whether pull requests get previews (they do unless turned off).
func (p PreviewConfig) On() bool { return p.Enabled == nil || *p.Enabled }

// LoadConfig reads dir/zyphron.yaml; it returns nil without error when there is none.
func LoadConfig(dir string) (*Config, error) {
	b, err := os.ReadFile(filepath.Join(dir, ConfigFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", ConfigFile, err)
	}
	return &c, nil
}

// service picks the service a single-service build describes: the only one, or "web".
func (c *Config) service() (ServiceConfig, bool) {
	if len(c.Services) == 1 {
		for _, s := range c.Services {
			return s, true
		}
	}
	s, ok := c.Services["web"]
	return s, ok
}
