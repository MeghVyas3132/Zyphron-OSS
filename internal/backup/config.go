package backup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cron"
)

// DefaultConfigPath is where the agent host keeps backup settings.
const DefaultConfigPath = "/etc/zyphron/backup.yaml"

// ManagedConfigPath is where the agent keeps the settings the dashboard wrote.
const ManagedConfigPath = "/var/lib/zyphron/agent/backup.yaml"

// Config is the backup.yaml file.
type Config struct {
	Target  Target  `yaml:"target"`
	Sources Sources `yaml:"sources"`
	// Schedule and TestSchedule are five-field cron, @daily and the like, or
	// "off": when the agent backs up (default daily at 03:00) and tests a
	// restore (default Sundays at 04:30), in Timezone (default UTC).
	Schedule     string `yaml:"schedule"`
	TestSchedule string `yaml:"test_schedule"`
	Timezone     string `yaml:"timezone"`
	Keep         Keep   `yaml:"keep"`
}

// ScheduleOff turns a schedule off.
const ScheduleOff = "off"

// Keep is the retention: how many daily, weekly and monthly snapshots of each
// source stay.
type Keep struct {
	Daily   int `yaml:"daily"`
	Weekly  int `yaml:"weekly"`
	Monthly int `yaml:"monthly"`
}

func (c Config) location() *time.Location {
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return time.UTC // LoadConfig checked it
	}
	return loc
}

// LoadConfig reads and checks a backup.yaml. Unknown keys are errors, so a typo
// can't silently disable part of a backup.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	c := Config{Schedule: "0 3 * * *", TestSchedule: "30 4 * * 0", Keep: Keep{Daily: 7, Weekly: 4, Monthly: 6},
		// Without the master key a restored database cannot be read: only an
		// explicit "paths: []" leaves it out.
		Sources: Sources{PostgresContainer: "zyphron-postgres", DBName: "zyphron", DBUser: "zyphron",
			Paths: []string{"/etc/zyphron", "/var/lib/zyphron/agent"}}}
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

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

var dbLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func (c Config) check() error {
	switch {
	case c.Target.Repo == "":
		return errors.New("target.repo is required")
	case c.Target.PasswordFile == "":
		return errors.New("target.password_file is required")
	case c.Sources.PostgresContainer == "" || c.Sources.DBName == "" || c.Sources.DBUser == "":
		return errors.New("sources.postgres_container, db_name and db_user must not be empty")
	}
	seen := map[string]bool{}
	for _, db := range c.Sources.Databases {
		switch {
		case !dbLabel.MatchString(db.Name):
			return fmt.Errorf("sources.databases: name %q must be a lowercase DNS label", db.Name)
		case db.Name == "zyphron":
			return errors.New("sources.databases: the name zyphron is Zyphron's own database")
		case seen[db.Name]:
			return fmt.Errorf("sources.databases: %s is listed twice", db.Name)
		case db.Container == "" || db.DB == "" || db.User == "":
			return fmt.Errorf("sources.databases: %s needs container, db and user", db.Name)
		}
		seen[db.Name] = true
	}
	for _, v := range c.Sources.Volumes {
		if !volumeName.MatchString(v) {
			return fmt.Errorf("sources.volumes: %q is not a Docker volume name", v)
		}
	}
	for key, spec := range map[string]string{"schedule": c.Schedule, "test_schedule": c.TestSchedule} {
		if spec == ScheduleOff {
			continue
		}
		if _, err := cron.Parse(spec); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	if k := c.Keep; k.Daily < 0 || k.Weekly < 0 || k.Monthly < 0 || k.Daily+k.Weekly+k.Monthly == 0 {
		return errors.New("keep: daily, weekly and monthly must not be negative, nor all zero")
	}
	for _, p := range c.Sources.Paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("sources.paths: %q is not an absolute path", p)
		}
	}
	return nil
}
