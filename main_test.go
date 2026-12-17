package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// validConfig returns a configuration parseConfig accepts, as a map so cases
// can change one key.
func validConfig() map[string]any {
	return map[string]any{
		"prefix":       "cgwalters",
		"sizes":        []string{"u1.large", "u1.xlarge"},
		"url":          "https://github.com/example-org",
		"runner_group": "bcvk",
		"app": map[string]any{
			"client_id":        "Iv1.0123",
			"installation_id":  42,
			"private_key_path": "/etc/runner-bcvk/app.pem",
		},
		"image":      "ghcr.io/example/runner-vm:latest",
		"cpus":       8,
		"memory_gib": 32,
		"state_dir":  "/var/tmp/runner-bcvk",
	}
}

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name   string
		change func(c map[string]any)
		raw    string
		err    string
	}{
		{name: "valid", change: func(c map[string]any) {}},
		{name: "empty prefix", change: func(c map[string]any) { c["prefix"] = "" }, err: "prefix must not be empty"},
		{name: "missing prefix", change: func(c map[string]any) { delete(c, "prefix") }, err: "prefix must not be empty"},
		{name: "prefix with a dot", change: func(c map[string]any) { c["prefix"] = "a.b" }, err: "may contain only"},
		{name: "unknown size", change: func(c map[string]any) { c["sizes"] = []string{"u1.huge"} }, err: `unknown size "u1.huge"`},
		{name: "no sizes", change: func(c map[string]any) { c["sizes"] = []string{} }, err: "at least one"},
		{name: "duplicate size", change: func(c map[string]any) { c["sizes"] = []string{"u1.large", "u1.large"} }, err: "listed twice"},
		{name: "size over budget", change: func(c map[string]any) { c["sizes"] = []string{"u1.4xlarge"} }, err: "more than the budget"},
		{name: "no budget", change: func(c map[string]any) { delete(c, "cpus") }, err: "cpus and memory_gib"},
		{name: "unknown field", change: func(c map[string]any) { c["size"] = []string{"u1.large"} }, err: `unknown field "size"`},
		{name: "repository URL", change: func(c map[string]any) { c["url"] = "https://github.com/org/repo" }, err: "organization URL"},
		{name: "http URL", change: func(c map[string]any) { c["url"] = "http://github.com/org" }, err: "organization URL"},
		{name: "no runner group", change: func(c map[string]any) { delete(c, "runner_group") }, err: "runner_group"},
		{name: "no key path", change: func(c map[string]any) { delete(c["app"].(map[string]any), "private_key_path") }, err: "private_key_path"},
		{name: "image like a flag", change: func(c map[string]any) { c["image"] = "--privileged" }, err: "image reference"},
		{name: "relative state dir", change: func(c map[string]any) { c["state_dir"] = "state" }, err: "absolute path"},
		{name: "state dir with colon", change: func(c map[string]any) { c["state_dir"] = "/a:b" }, err: "absolute path"},
		{name: "bad duration", change: func(c map[string]any) { c["idle_timeout"] = "soon" }, err: "invalid duration"},
		{name: "negative duration", change: func(c map[string]any) { c["max_lifetime"] = "-1h" }, err: "must be positive"},
		{name: "trailing data", raw: `{} {}`, err: "trailing data"},
		{name: "trailing bracket", raw: `{} ]`, err: "trailing data"},
		{name: "not JSON", raw: `prefix = "cgwalters"`, err: "parsing configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := tt.raw
			if tt.change != nil {
				m := validConfig()
				tt.change(m)
				b, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				raw = string(b)
			}
			c, err := parseConfig(strings.NewReader(raw))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got error %v, want one containing %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := c.ScaleSetName(c.sizes[1].Name), "cgwalters.bcvk-u1.xlarge"; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if c.org != "example-org" || c.WorkDiskGiB != defaultWorkDiskGiB || c.IdleTimeout.Duration != defaultIdleTimeout {
				t.Errorf("got org %q, disk %d, idle %v; want the defaults", c.org, c.WorkDiskGiB, c.IdleTimeout)
			}
		})
	}
}

func TestParseConfigDuration(t *testing.T) {
	m := validConfig()
	m["idle_timeout"] = "90s"
	b, _ := json.Marshal(m)
	c, err := parseConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if c.IdleTimeout.Duration != 90*time.Second || c.ShutdownTimeout.Duration != defaultShutdownTimeout {
		t.Errorf("got idle %v and shutdown %v", c.IdleTimeout, c.ShutdownTimeout)
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	m := validConfig()
	m["app"].(map[string]any)["private_key_path"] = filepath.Join(dir, "missing.pem")
	b, _ := json.Marshal(m)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--config", path}, &out); err == nil || !strings.Contains(err.Error(), "reading the App's private key") {
		t.Errorf("got %v, want an error reading the key", err)
	}

	for _, args := range [][]string{nil, {"--config", path, "extra"}, {"--config", filepath.Join(dir, "missing.json")}} {
		if err := run(args, &out); err == nil {
			t.Errorf("run(%q) succeeded, want an error", args)
		}
	}
}
