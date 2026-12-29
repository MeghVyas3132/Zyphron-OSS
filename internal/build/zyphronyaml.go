package build

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ConfigFile is the repository's own settings file.
const ConfigFile = "zyphron.yaml"

// Config is zyphron.yaml. Unknown keys are an error.
type Config struct {
	Name     string                   `yaml:"name"`
	Services map[string]ServiceConfig `yaml:"services"` // by their names in Zyphron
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
	Env      map[string]string `yaml:"env"` // a preview's whole env (production's never reaches one)
}

// On reports whether pull requests get previews (they do unless turned off).
func (p PreviewConfig) On() bool { return p.Enabled == nil || *p.Enabled }

// LoadConfig reads dir/zyphron.yaml; it returns nil without error when there is none.
func LoadConfig(dir string) (*Config, error) {
	b, err := readIn(dir, ConfigFile)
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

// service picks what the file says about service name. A file with one service
// describes whatever is built from the repository.
func (c *Config) service(name string) (ServiceConfig, error) {
	if s, ok := c.Services[name]; ok || len(c.Services) == 0 {
		return s, nil
	}
	names := slices.Sorted(maps.Keys(c.Services))
	if len(names) == 1 {
		return c.Services[names[0]], nil
	}
	// Building another service's image would put it online in this one's place.
	return ServiceConfig{}, fmt.Errorf("%s describes the services %s, but not %s, which this run builds: add it there", ConfigFile,
		strings.Join(names, ", "), name)
}
