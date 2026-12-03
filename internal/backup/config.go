package backup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

// DefaultConfigPath is where the agent host keeps backup settings.
const DefaultConfigPath = "/etc/zyphron/backup.yaml"

// Config is the backup.yaml file.
type Config struct {
	Target  Target  `yaml:"target"`
	Sources Sources `yaml:"sources"`
}

// LoadConfig reads and checks a backup.yaml. Unknown keys are errors, so a typo
// can't silently disable part of a backup.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.check(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func (c Config) check() error {
	switch {
	case c.Target.Repo == "":
		return errors.New("target.repo is required")
	case c.Target.PasswordFile == "":
		return errors.New("target.password_file is required")
	case c.Sources.PostgresContainer == "" || c.Sources.DBName == "" || c.Sources.DBUser == "":
		return errors.New("sources.postgres_container, db_name and db_user are required")
	}
	for _, p := range c.Sources.Paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("sources.paths: %q is not an absolute path", p)
		}
	}
	return nil
}
