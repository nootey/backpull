package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// placeholders in output/output_dir; expansion happens in util.Expand
var placeholderRe = regexp.MustCompile(`\{[^{}]*\}`)

const (
	defaultJobTimeout = 2 * time.Minute
	maxJobTimeout     = 12 * time.Hour
)

// LocalHost is the host value of a job that runs on this machine. It is
// reserved, so no hosts entry may use it as a name.
const LocalHost = "local"

type Config struct {
	Hosts       []Host `yaml:"hosts"`
	Log         Log    `yaml:"log"`
	Destination string `yaml:"destination"`
	// OutputPath expands the {output_path} placeholder in a job's output_dir.
	OutputPath string `yaml:"output_path"`
	Jobs       []Job  `yaml:"jobs"`
	// LegacySSH catches the ssh block that hosts replaced, so an old config
	// fails with a pointer to hosts instead of a bare unknown-field error.
	LegacySSH yaml.Node `yaml:"ssh"`
}

// Host is an SSH server that remote jobs run on.
type Host struct {
	Name    string `yaml:"name"`
	Host    string `yaml:"host"`
	User    string `yaml:"user"`
	Port    int    `yaml:"port"`
	KeyFile string `yaml:"key_file"`
}

type Log struct {
	Level string `yaml:"level"`
}

type Job struct {
	Name    string   `yaml:"name"`
	Command string   `yaml:"command"`
	Output  string   `yaml:"output"`
	Timeout Duration `yaml:"timeout"`
	// OutputDir, when set, receives the output file directly, bypassing the
	// destination's <timestamp>/<name> layout. It must already exist.
	// Supports the same placeholders as Output.
	OutputDir string `yaml:"output_dir"`
	// Manual jobs are skipped unless named explicitly via -only.
	Manual bool `yaml:"manual"`
	// Host names the hosts entry the job runs on, or is LocalHost for a job
	// that runs on this machine.
	Host string `yaml:"host"`
	// LegacyLocal catches the local flag that host: local replaced, so an
	// old config fails with a pointer to it instead of a bare unknown-field error.
	LegacyLocal yaml.Node `yaml:"local"`
	// OutputRoot is the config's output_path, set only for jobs whose
	// output_dir was built from {output_path}. Those directories may be
	// created, because the root existing proves the drive is mounted.
	OutputRoot string `yaml:"-"`
}

type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	for i := range cfg.Hosts {
		if cfg.Hosts[i].Port == 0 {
			cfg.Hosts[i].Port = 22
		}
	}
	for i := range cfg.Jobs {
		if cfg.Jobs[i].Timeout == 0 {
			cfg.Jobs[i].Timeout = Duration(defaultJobTimeout)
		}
		// {output_path} is static, so expand it here with parameters
		// depend on run time and are expanded later by util.Expand
		if strings.Contains(cfg.Jobs[i].OutputDir, "{output_path}") {
			if cfg.OutputPath == "" {
				return nil, fmt.Errorf("job %q: output_dir uses {output_path}, but output_path is not set", cfg.Jobs[i].Name)
			}
			cfg.Jobs[i].OutputDir = strings.ReplaceAll(cfg.Jobs[i].OutputDir, "{output_path}", cfg.OutputPath)
			cfg.Jobs[i].OutputRoot = cfg.OutputPath
		}
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	if c.LegacySSH.Kind != 0 {
		return errors.New("the ssh block was replaced by hosts: list each server under hosts with a name, and set host on each job (see config.example.yaml)")
	}

	// a config of only local jobs never connects, so hosts may be omitted
	hosts := make(map[string]bool, len(c.Hosts))
	for i, h := range c.Hosts {
		if h.Name == "" {
			return fmt.Errorf("hosts[%d]: name is required", i)
		}
		if h.Name == LocalHost {
			return fmt.Errorf("hosts[%d]: name %q is reserved for local jobs", i, h.Name)
		}
		if hosts[h.Name] {
			return fmt.Errorf("duplicate host name %q", h.Name)
		}
		hosts[h.Name] = true

		if err := h.validate(); err != nil {
			return fmt.Errorf("host %q: %w", h.Name, err)
		}
	}

	if c.Destination == "" {
		return errors.New("destination is required")
	}
	if len(c.Jobs) == 0 {
		return errors.New("jobs must list at least one job")
	}

	seen := make(map[string]bool, len(c.Jobs))
	seenPath := make(map[string]string) // cleaned output_dir path -> job name
	for i, j := range c.Jobs {
		if j.Name == "" {
			return fmt.Errorf("jobs[%d]: name is required", i)
		}
		if seen[j.Name] {
			return fmt.Errorf("duplicate job name %q", j.Name)
		}
		seen[j.Name] = true

		if err := j.validate(); err != nil {
			return fmt.Errorf("job %q: %w", j.Name, err)
		}
		if j.Host != LocalHost && !hosts[j.Host] {
			return fmt.Errorf("job %q: host %q is not in hosts", j.Name, j.Host)
		}

		// jobs without output_dir land in <timestamp>/<name>/, so unique
		// names already keep them apart; only output_dir jobs can collide
		if j.OutputDir != "" {
			p := filepath.Clean(filepath.Join(j.OutputDir, j.Output))
			if prev, ok := seenPath[p]; ok {
				return fmt.Errorf("job %q: output_dir path %s already used by job %q", j.Name, p, prev)
			}
			seenPath[p] = j.Name
		}
	}
	return nil
}

func (h *Host) validate() error {
	if h.Host == "" {
		return errors.New("host is required")
	}
	if h.User == "" {
		return errors.New("user is required")
	}
	if h.Port < 1 || h.Port > 65535 {
		return fmt.Errorf("port %d is out of range 1-65535", h.Port)
	}
	return nil
}

func (j *Job) validate() error {
	if j.Command == "" {
		return errors.New("command is required")
	}
	if j.Output == "" {
		return errors.New("output is required")
	}
	if j.LegacyLocal.Kind != 0 {
		return errors.New("local was replaced by host: local")
	}
	if j.Host == "" {
		return fmt.Errorf("host is required: name a hosts entry, or use %q", LocalHost)
	}
	// output is joined into the run directory, so it must be a bare filename
	if strings.ContainsAny(j.Output, `/\`) {
		return fmt.Errorf("output %q must be a filename, not a path", j.Output)
	}
	if err := validatePlaceholders("output", j.Output); err != nil {
		return err
	}
	if err := validatePlaceholders("output_dir", j.OutputDir); err != nil {
		return err
	}
	if d := time.Duration(j.Timeout); d <= 0 || d > maxJobTimeout {
		return fmt.Errorf("timeout %s must be between 0 and %s", d, maxJobTimeout)
	}
	return nil
}

func validatePlaceholders(field, s string) error {
	for _, p := range placeholderRe.FindAllString(s, -1) {
		if p != "{date}" && p != "{year}" && p != "{month}" {
			return fmt.Errorf("%s %q contains unknown placeholder %s (supported: {date}, {year}, {month})", field, s, p)
		}
	}
	return nil
}
