package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeExec(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseValid(t *testing.T) {
	dir := t.TempDir()
	sbxPath := writeExec(t, dir, "sbx", 0o755)
	tool := writeExec(t, dir, "tool", 0o755)

	cfg, err := Parse([]byte(`{
		"port": 18080,
		"sbx_path": "` + sbxPath + `",
		"env": {"PATH": "/usr/bin:/bin", "AWS_VAULT_PROMPT": "osascript"},
		"sandboxes": [
			{"name": "claude-proj", "calls": {"aws": ["` + tool + `", "export", "--format=json", "dev"]}},
			{"name": "other.box_2", "placeholder": "sbx-ph-123", "calls": {"foo": ["` + tool + `"]}}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 18080 || cfg.SbxPath != sbxPath {
		t.Errorf("port/sbx_path = %d %q", cfg.Port, cfg.SbxPath)
	}
	if cfg.SecretHost != "localhost" {
		t.Errorf("secret_host default = %q", cfg.SecretHost)
	}
	if cfg.Timeout != 300*time.Second {
		t.Errorf("timeout default = %v", cfg.Timeout)
	}
	if cfg.Env["AWS_VAULT_PROMPT"] != "osascript" {
		t.Errorf("env = %v", cfg.Env)
	}
	if len(cfg.Sandboxes) != 2 || cfg.Sandboxes[1].Placeholder != "sbx-ph-123" {
		t.Fatalf("sandboxes = %+v", cfg.Sandboxes)
	}
	if got := strings.Join(cfg.Sandboxes[0].Calls["aws"], " "); got != tool+" export --format=json dev" {
		t.Errorf("argv = %q", got)
	}
}

func TestParseOverrides(t *testing.T) {
	dir := t.TempDir()
	sbxPath := writeExec(t, dir, "sbx", 0o755)
	cfg, err := Parse([]byte(`{"port": 1, "sbx_path": "` + sbxPath + `", "secret_host": "localhost:18080",
		"timeout_seconds": 5, "sandboxes": [{"name": "a", "calls": {"x": ["` + sbxPath + `"]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SecretHost != "localhost:18080" || cfg.Timeout != 5*time.Second {
		t.Errorf("got %q %v", cfg.SecretHost, cfg.Timeout)
	}
}

func TestParseInvalid(t *testing.T) {
	dir := t.TempDir()
	sbxPath := writeExec(t, dir, "sbx", 0o755)
	tool := writeExec(t, dir, "tool", 0o755)
	noexec := writeExec(t, dir, "noexec", 0o644)

	base := func(sandboxes string) string {
		return `{"port": 18080, "sbx_path": "` + sbxPath + `", "sandboxes": ` + sandboxes + `}`
	}
	okCalls := `{"x": ["` + tool + `"]}`

	tests := map[string]string{
		"not json":           `{`,
		"trailing data":      base(`[{"name": "a", "calls": `+okCalls+`}]`) + `{}`,
		"unknown field":      `{"port": 1, "bogus": true}`,
		"unknown sb field":   base(`[{"name": "a", "calls": ` + okCalls + `, "extra": 1}]`),
		"missing port":       `{"sbx_path": "` + sbxPath + `", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"port zero":          `{"port": 0, "sbx_path": "` + sbxPath + `", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"port too large":     `{"port": 70000, "sbx_path": "` + sbxPath + `", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"missing sbx_path":   `{"port": 1, "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"relative sbx_path":  `{"port": 1, "sbx_path": "sbx", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"dash secret_host":   `{"port": 1, "sbx_path": "` + sbxPath + `", "secret_host": "-x", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"empty secret_host":  `{"port": 1, "sbx_path": "` + sbxPath + `", "secret_host": "", "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"zero timeout":       `{"port": 1, "sbx_path": "` + sbxPath + `", "timeout_seconds": 0, "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"bad env name":       `{"port": 1, "sbx_path": "` + sbxPath + `", "env": {"A-B": "x"}, "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
		"no sandboxes":       base(`[]`),
		"empty name":         base(`[{"name": "", "calls": ` + okCalls + `}]`),
		"dash name":          base(`[{"name": "-a", "calls": ` + okCalls + `}]`),
		"name with slash":    base(`[{"name": "a/b", "calls": ` + okCalls + `}]`),
		"duplicate name":     base(`[{"name": "a", "calls": ` + okCalls + `}, {"name": "a", "calls": ` + okCalls + `}]`),
		"dash placeholder":   base(`[{"name": "a", "placeholder": "--rm", "calls": ` + okCalls + `}]`),
		"empty placeholder":  base(`[{"name": "a", "placeholder": "", "calls": ` + okCalls + `}]`),
		"space placeholder":  base(`[{"name": "a", "placeholder": "a b", "calls": ` + okCalls + `}]`),
		"rand placeholder":   base(`[{"name": "a", "placeholder": "sk-{rand}", "calls": ` + okCalls + `}]`),
		"no calls":           base(`[{"name": "a", "calls": {}}]`),
		"bad call name":      base(`[{"name": "a", "calls": {"a/b": ["` + tool + `"]}}]`),
		"dot call name":      base(`[{"name": "a", "calls": {"..": ["` + tool + `"]}}]`),
		"empty argv":         base(`[{"name": "a", "calls": {"x": []}}]`),
		"relative argv0":     base(`[{"name": "a", "calls": {"x": ["tool"]}}]`),
		"missing argv0":      base(`[{"name": "a", "calls": {"x": ["` + dir + `/missing"]}}]`),
		"directory argv0":    base(`[{"name": "a", "calls": {"x": ["` + dir + `"]}}]`),
		"non-exec argv0":     base(`[{"name": "a", "calls": {"x": ["` + noexec + `"]}}]`),
		"nul in argv":        base(`[{"name": "a", "calls": {"x": ["` + tool + `", "a\u0000b"]}}]`),
		"top-level array":    `[]`,
		"wrong type for env": `{"port": 1, "sbx_path": "` + sbxPath + `", "env": {"A": 1}, "sandboxes": [{"name": "a", "calls": ` + okCalls + `}]}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input)); err == nil {
				t.Errorf("expected an error for %s", input)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	sbxPath := writeExec(t, dir, "sbx", 0o755)
	p := filepath.Join(dir, "config.json")
	data := `{"port": 1, "sbx_path": "` + sbxPath + `", "sandboxes": [{"name": "a", "calls": {"x": ["` + sbxPath + `"]}}]}`
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("expected an error for a missing file")
	}
}
