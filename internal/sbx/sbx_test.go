package sbx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeSbx(t *testing.T, body string) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "sbx")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + dir + "/args'\ncat > '" + dir + "/stdin'\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSetToken(t *testing.T) {
	path, dir := fakeSbx(t, "")
	if err := SetToken(context.Background(), path, "box", "host.docker.internal", "", "tok-123"); err != nil {
		t.Fatal(err)
	}
	want := "secret\nset-custom\n--sandbox\nbox\n--host\nhost.docker.internal\n--env\nSBX_HOSTCALL_TOKEN\n--value-stdin\n"
	if got := read(t, filepath.Join(dir, "args")); got != want {
		t.Errorf("args = %q, want %q", got, want)
	}
	if got := read(t, filepath.Join(dir, "stdin")); got != "tok-123" {
		t.Errorf("stdin = %q, want the token without a newline", got)
	}
}

func TestSetTokenPlaceholder(t *testing.T) {
	path, dir := fakeSbx(t, "")
	if err := SetToken(context.Background(), path, "box", "localhost", "ph-1", "tok"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "args")); !strings.HasSuffix(got, "--value-stdin\n--placeholder\nph-1\n") {
		t.Errorf("args = %q", got)
	}
}

func TestSetTokenFailureRedactsToken(t *testing.T) {
	path, _ := fakeSbx(t, "echo \"sandbox not found; value was secret-tok\" >&2\nexit 3\n")
	err := SetToken(context.Background(), path, "box", "localhost", "", "secret-tok")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "secret-tok") {
		t.Errorf("error leaks the token: %v", err)
	}
	if !strings.Contains(err.Error(), "sandbox not found") || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("error = %v", err)
	}
}

func TestPlaceholder(t *testing.T) {
	path, dir := fakeSbx(t, `cat <<'EOF'
{"secrets": [{"scope": "global", "type": "service", "name": "github", "secret": "(stored)"}],
 "custom_secrets": [
  {"scope": "global", "targets": ["localhost"], "env": "SBX_HOSTCALL_TOKEN", "placeholder": "ph-global", "secret": "a***"},
  {"scope": "box", "targets": ["localhost"], "env": "OTHER", "placeholder": "ph-other", "secret": "b***"},
  {"scope": "box", "targets": ["localhost"], "env": "SBX_HOSTCALL_TOKEN", "placeholder": "sbx-cs-abc", "secret": "c***", "future": 1}
 ],
 "shadowed_services": [], "env_only_count": 0}
EOF
`)
	got, err := Placeholder(context.Background(), path, "box")
	if err != nil {
		t.Fatal(err)
	}
	if got != "sbx-cs-abc" {
		t.Errorf("placeholder = %q", got)
	}
	if args := read(t, filepath.Join(dir, "args")); args != "secret\nls\n--json\n--sandbox\nbox\n" {
		t.Errorf("args = %q", args)
	}
}

func TestPlaceholderNone(t *testing.T) {
	path, _ := fakeSbx(t, `echo '{"secrets": [], "custom_secrets": [{"scope": "other", "env": "SBX_HOSTCALL_TOKEN", "placeholder": "x"}]}'`)
	got, err := Placeholder(context.Background(), path, "box")
	if err != nil || got != "" {
		t.Errorf("Placeholder = %q, %v; want none", got, err)
	}
}

func TestPlaceholderErrors(t *testing.T) {
	entry := func(ph string) string {
		return `{"scope": "box", "env": "SBX_HOSTCALL_TOKEN", "placeholder": "` + ph + `"}`
	}
	for name, tc := range map[string]struct{ body, want string }{
		"command fails": {"echo 'unknown sandbox box' >&2; exit 2", "unknown sandbox box"},
		"not json":      {"echo 'SCOPE TARGETS'", "cannot parse"},
		"duplicate":     {"echo '{\"custom_secrets\": [" + entry("a") + ", " + entry("b") + "]}'", "more than one"},
		"dash":          {"echo '{\"custom_secrets\": [" + entry("-x") + "]}'", "unexpected placeholder"},
		"empty":         {"echo '{\"custom_secrets\": [" + entry("") + "]}'", "unexpected placeholder"},
	} {
		path, _ := fakeSbx(t, tc.body)
		_, err := Placeholder(context.Background(), path, "box")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
