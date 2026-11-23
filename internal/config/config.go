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
	// DefaultSecretHost is matched by the sbx proxy against the request after
	// it has rewritten host.docker.internal to localhost, so a secret scoped
	// to host.docker.internal is never substituted.
	DefaultSecretHost     = "localhost"
	DefaultTimeoutSeconds = 300
	maxTimeoutSeconds     = 86400
	maxPlaceholderLen     = 256
)

var (
	sandboxNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	callNameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	secretHostRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)
	placeholderRE = regexp.MustCompile(`^[!-~]+$`)
	envNameRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Config is a validated configuration with defaults applied.
type Config struct {
	Port       int
	SbxPath    string
	SecretHost string
	Timeout    time.Duration
	Env        map[string]string
	Sandboxes  []Sandbox
}

// Sandbox maps one sbx sandbox to the calls it may make.
type Sandbox struct {
	Name        string
	Placeholder string
	Calls       map[string][]string
}

type fileConfig struct {
	Port           *int              `json:"port"`
	SbxPath        string            `json:"sbx_path"`
	SecretHost     *string           `json:"secret_host"`
	TimeoutSeconds *int              `json:"timeout_seconds"`
	Env            map[string]string `json:"env"`
	Sandboxes      []fileSandbox     `json:"sandboxes"`
}

type fileSandbox struct {
	Name        string              `json:"name"`
	Placeholder *string             `json:"placeholder"`
	Calls       map[string][]string `json:"calls"`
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
		SecretHost: DefaultSecretHost,
		Timeout:    DefaultTimeoutSeconds * time.Second,
		Env:        map[string]string{},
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

	if f.SecretHost != nil {
		if !secretHostRE.MatchString(*f.SecretHost) {
			return nil, fmt.Errorf("secret_host %q is not a valid host name", *f.SecretHost)
		}
		cfg.SecretHost = *f.SecretHost
	}

	if f.TimeoutSeconds != nil {
		if *f.TimeoutSeconds < 1 || *f.TimeoutSeconds > maxTimeoutSeconds {
			return nil, fmt.Errorf("timeout_seconds must be between 1 and %d", maxTimeoutSeconds)
		}
		cfg.Timeout = time.Duration(*f.TimeoutSeconds) * time.Second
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

	if f.Placeholder != nil {
		p := *f.Placeholder
		if !placeholderRE.MatchString(p) || strings.HasPrefix(p, "-") || len(p) > maxPlaceholderLen {
			return Sandbox{}, fmt.Errorf("placeholder %q must be printable ASCII without spaces and must not start with '-'", p)
		}
		if strings.Contains(p, "{rand}") {
			return Sandbox{}, fmt.Errorf("placeholder %q must not contain {rand}: it must be the same on every start", p)
		}
		sb.Placeholder = p
	}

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
