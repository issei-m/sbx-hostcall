// Package config loads and validates the sbx-hostcall configuration file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultTimeoutSeconds  = 300
	DefaultCooldownSeconds = 30
	maxTimeoutSeconds      = 86400
	maxCooldownSeconds     = 86400
)

var (
	// Sandbox names are matched against the names sbx reports and are often
	// written into argv for sbx, so they must not start with '-'.
	sandboxNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	// Call names are single URL path segments.
	callNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	envNameRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Config is a validated configuration with defaults applied.
type Config struct {
	Port      int
	SbxPath   string
	Timeout   time.Duration
	Cooldown  time.Duration
	Env       map[string]string
	Sandboxes []Sandbox
}

// Sandbox maps one sbx sandbox to the calls it may make.
type Sandbox struct {
	Name  string
	Calls map[string][]string
}

type fileConfig struct {
	Port            *int              `json:"port"`
	SbxPath         string            `json:"sbx_path"`
	TimeoutSeconds  *int              `json:"timeout_seconds"`
	CooldownSeconds *int              `json:"cooldown_seconds"`
	Env             map[string]string `json:"env"`
	Sandboxes       []fileSandbox     `json:"sandboxes"`
}

type fileSandbox struct {
	Name  string              `json:"name"`
	Calls map[string][]string `json:"calls"`
}

// Load reads and validates the configuration file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates a JSON configuration.
func Parse(data []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f fileConfig
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("parse: unexpected data after the top-level object")
	}
	return f.validate()
}

func (f *fileConfig) validate() (*Config, error) {
	cfg := &Config{
		Timeout:  DefaultTimeoutSeconds * time.Second,
		Cooldown: DefaultCooldownSeconds * time.Second,
		Env:      map[string]string{},
	}

	if f.Port == nil {
		return nil, errors.New("port is required")
	}
	if *f.Port < 1 || *f.Port > 65535 {
		return nil, fmt.Errorf("port %d is out of range", *f.Port)
	}
	cfg.Port = *f.Port

	if f.SbxPath == "" {
		return nil, errors.New("sbx_path is required")
	}
	if err := checkExecutable(f.SbxPath); err != nil {
		return nil, fmt.Errorf("sbx_path: %w", err)
	}
	cfg.SbxPath = f.SbxPath

	if f.TimeoutSeconds != nil {
		if *f.TimeoutSeconds < 1 || *f.TimeoutSeconds > maxTimeoutSeconds {
			return nil, fmt.Errorf("timeout_seconds must be between 1 and %d", maxTimeoutSeconds)
		}
		cfg.Timeout = time.Duration(*f.TimeoutSeconds) * time.Second
	}

	if f.CooldownSeconds != nil {
		if *f.CooldownSeconds < 0 || *f.CooldownSeconds > maxCooldownSeconds {
			return nil, fmt.Errorf("cooldown_seconds must be between 0 and %d", maxCooldownSeconds)
		}
		cfg.Cooldown = time.Duration(*f.CooldownSeconds) * time.Second
	}

	for k, v := range f.Env {
		if !envNameRE.MatchString(k) {
			return nil, fmt.Errorf("env: %q is not a valid variable name", k)
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("env: value of %s contains a NUL byte", k)
		}
		cfg.Env[k] = v
	}

	if len(f.Sandboxes) == 0 {
		return nil, errors.New("sandboxes must not be empty")
	}
	seen := map[string]bool{}
	for i, fs := range f.Sandboxes {
		sb, err := fs.validate()
		if err != nil {
			return nil, fmt.Errorf("sandboxes[%d]: %w", i, err)
		}
		if seen[sb.Name] {
			return nil, fmt.Errorf("sandboxes[%d]: duplicate sandbox name %q", i, sb.Name)
		}
		seen[sb.Name] = true
		cfg.Sandboxes = append(cfg.Sandboxes, sb)
	}
	return cfg, nil
}

func (f *fileSandbox) validate() (Sandbox, error) {
	if !sandboxNameRE.MatchString(f.Name) {
		return Sandbox{}, fmt.Errorf("name %q is not a valid sandbox name", f.Name)
	}
	sb := Sandbox{Name: f.Name, Calls: map[string][]string{}}

	if len(f.Calls) == 0 {
		return Sandbox{}, fmt.Errorf("sandbox %q: calls must not be empty", f.Name)
	}
	for name, argv := range f.Calls {
		if !callNameRE.MatchString(name) {
			return Sandbox{}, fmt.Errorf("sandbox %q: %q is not a valid call name", f.Name, name)
		}
		if len(argv) == 0 {
			return Sandbox{}, fmt.Errorf("sandbox %q: call %q: argv must not be empty", f.Name, name)
		}
		for _, a := range argv {
			if strings.ContainsRune(a, 0) {
				return Sandbox{}, fmt.Errorf("sandbox %q: call %q: argv contains a NUL byte", f.Name, name)
			}
		}
		if err := checkExecutable(argv[0]); err != nil {
			return Sandbox{}, fmt.Errorf("sandbox %q: call %q: %w", f.Name, name, err)
		}
		sb.Calls[name] = append([]string(nil), argv...)
	}
	return sb, nil
}

func checkExecutable(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%q is not an absolute path", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%q is not an executable file", path)
	}
	return nil
}
