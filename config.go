package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Size is a bcvk instance type and what it takes from the shared budget.
type Size struct {
	Name      string
	CPUs      int
	MemoryMiB int
}

// knownSizes are the instance types `bcvk ephemeral run --itype` accepts,
// from bcvk's crates/kit/src/instancetypes.rs.
var knownSizes = []Size{
	{"u1.nano", 1, 512},
	{"u1.micro", 1, 1024},
	{"u1.small", 1, 2 * 1024},
	{"u1.medium", 1, 4 * 1024},
	{"u1.2xmedium", 2, 4 * 1024},
	{"u1.large", 2, 8 * 1024},
	{"u1.xlarge", 4, 16 * 1024},
	{"u1.2xlarge", 8, 32 * 1024},
	{"u1.4xlarge", 16, 64 * 1024},
	{"u1.8xlarge", 32, 128 * 1024},
}

// validPrefix has no dot, so the first dot of a scale set name always ends
// the prefix.
var validPrefix = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Defaults for the optional keys.
const (
	defaultWorkDiskGiB     = 50
	defaultIdleTimeout     = 5 * time.Minute
	defaultMaxLifetime     = 6 * time.Hour
	defaultShutdownTimeout = 30 * time.Minute
)

// Duration is a time.Duration written as a string such as "5m".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("a duration is a string such as \"5m\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be positive", s)
	}
	d.Duration = v
	return nil
}

// App is the GitHub App the launcher authenticates as.
type App struct {
	ClientID       string `json:"client_id"`
	InstallationID int64  `json:"installation_id"`
	// PrivateKeyPath is a PEM file. The key itself is never in the
	// configuration, so the configuration can be shown or logged.
	PrivateKeyPath string `json:"private_key_path"`
}

// Config is the launcher's configuration file.
type Config struct {
	// Prefix starts every scale set name, as in PREFIX.bcvk-u1.large.
	Prefix string `json:"prefix"`
	// Sizes are the instance types to offer, one scale set each.
	Sizes []string `json:"sizes"`
	// URL is the organization the scale sets are registered in, as
	// https://github.com/ORG.
	URL string `json:"url"`
	// RunnerGroup is the organization runner group of the scale sets. It
	// must exclude public repositories.
	RunnerGroup string `json:"runner_group"`
	App         App    `json:"app"`
	// Image is the bootc image every VM boots.
	Image string `json:"image"`
	// CPUs and MemoryGiB are the budget all sizes share.
	CPUs      int `json:"cpus"`
	MemoryGiB int `json:"memory_gib"`
	// StateDir holds each VM's config directory and work disk, named after
	// the VM. Those left from an earlier run are removed on start.
	StateDir        string   `json:"state_dir"`
	WorkDiskGiB     int      `json:"work_disk_gib"`
	IdleTimeout     Duration `json:"idle_timeout"`
	MaxLifetime     Duration `json:"max_lifetime"`
	ShutdownTimeout Duration `json:"shutdown_timeout"`

	// org is the organization name from URL.
	org string
	// sizes are Sizes, looked up.
	sizes []Size
}

// parseConfig reads a configuration and refuses one it cannot act on.
func parseConfig(r io.Reader) (*Config, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing configuration: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("parsing configuration: trailing data after the JSON object")
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.Prefix == "" {
		return errors.New("prefix must not be empty")
	}
	if !validPrefix.MatchString(c.Prefix) {
		return fmt.Errorf("prefix %q may contain only letters, digits, '-' and '_'", c.Prefix)
	}
	if len(c.Sizes) == 0 {
		return errors.New("sizes must list at least one instance type")
	}
	if c.CPUs <= 0 || c.MemoryGiB <= 0 {
		return errors.New("cpus and memory_gib must be positive")
	}
	for i, name := range c.Sizes {
		j := slices.IndexFunc(knownSizes, func(s Size) bool { return s.Name == name })
		if j < 0 {
			names := make([]string, len(knownSizes))
			for k, s := range knownSizes {
				names[k] = s.Name
			}
			return fmt.Errorf("unknown size %q; known sizes: %v", name, names)
		}
		if slices.Contains(c.Sizes[:i], name) {
			return fmt.Errorf("size %q is listed twice", name)
		}
		size := knownSizes[j]
		// A size that can never fit would wait forever at the head of the
		// queue and block every other size.
		if size.CPUs > c.CPUs || size.MemoryMiB > c.MemoryGiB*1024 {
			return fmt.Errorf("size %q needs %d CPUs and %d MiB, more than the budget of %d CPUs and %d GiB", name, size.CPUs, size.MemoryMiB, c.CPUs, c.MemoryGiB)
		}
		c.sizes = append(c.sizes, size)
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("url %q must be an organization URL such as https://github.com/ORG", c.URL)
	}
	c.org = strings.Trim(u.Path, "/")
	if c.org == "" || strings.Contains(c.org, "/") {
		return fmt.Errorf("url %q must be an organization URL such as https://github.com/ORG", c.URL)
	}
	if c.RunnerGroup == "" {
		return errors.New("runner_group must not be empty")
	}
	if c.App.ClientID == "" || c.App.InstallationID <= 0 || c.App.PrivateKeyPath == "" {
		return errors.New("app needs client_id, installation_id and private_key_path")
	}
	if c.Image == "" || strings.HasPrefix(c.Image, "-") {
		return fmt.Errorf("image %q must be an image reference", c.Image)
	}
	if c.StateDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("state_dir is not set and there is no default: %w", err)
		}
		c.StateDir = filepath.Join(dir, "runner-bcvk")
	}
	// bcvk splits its mount options at ':'.
	if !filepath.IsAbs(c.StateDir) || strings.Contains(c.StateDir, ":") {
		return fmt.Errorf("state_dir %q must be an absolute path without ':'", c.StateDir)
	}
	if c.WorkDiskGiB < 0 {
		return errors.New("work_disk_gib must not be negative")
	}
	if c.WorkDiskGiB == 0 {
		c.WorkDiskGiB = defaultWorkDiskGiB
	}
	for _, d := range []struct {
		v   *Duration
		def time.Duration
	}{
		{&c.IdleTimeout, defaultIdleTimeout},
		{&c.MaxLifetime, defaultMaxLifetime},
		{&c.ShutdownTimeout, defaultShutdownTimeout},
	} {
		if d.v.Duration == 0 {
			d.v.Duration = d.def
		}
	}
	return nil
}

// ScaleSetName is the name, and only label, of a size's scale set.
func (c *Config) ScaleSetName(size string) string {
	return c.Prefix + ".bcvk-" + size
}
