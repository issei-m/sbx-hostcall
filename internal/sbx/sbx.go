// Package sbx registers tokens with the Docker Sandboxes CLI.
package sbx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// TokenEnv is the environment variable that carries the token placeholder
// inside the sandbox.
const TokenEnv = "SBX_HOSTCALL_TOKEN"

const (
	commandTimeout = 60 * time.Second
	maxErrorOutput = 1024
)

var placeholderRE = regexp.MustCompile(`^[!-~]+$`)

// SetToken registers token as a custom secret scoped to sandbox. The token
// is passed on stdin only, never through argv, the environment or files.
func SetToken(ctx context.Context, sbxPath, sandbox, secretHost, placeholder, token string) error {
	args := []string{
		"secret", "set-custom",
		"--sandbox", sandbox,
		"--host", secretHost,
		"--env", TokenEnv,
		"--value-stdin",
	}
	if placeholder != "" {
		args = append(args, "--placeholder", placeholder)
	}

	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sbxPath, args...)
	cmd.Stdin = strings.NewReader(token)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(strings.ReplaceAll(out.String(), token, "[REDACTED]"))
		if len(msg) > maxErrorOutput {
			msg = msg[:maxErrorOutput] + "..."
		}
		if msg == "" {
			return fmt.Errorf("sbx secret set-custom: %w", err)
		}
		return fmt.Errorf("sbx secret set-custom: %w: %s", err, msg)
	}
	return nil
}

// Placeholder returns the placeholder of the custom secret that sets TokenEnv
// in sandbox's scope, or "" if there is none. Only the placeholder is read;
// the masked secret value in the listing is ignored.
func Placeholder(ctx context.Context, sbxPath, sandbox string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, sbxPath, "secret", "ls", "--json", "--sandbox", sandbox)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxErrorOutput {
			msg = msg[:maxErrorOutput] + "..."
		}
		if msg == "" {
			return "", fmt.Errorf("sbx secret ls: %w", err)
		}
		return "", fmt.Errorf("sbx secret ls: %w: %s", err, msg)
	}

	var list struct {
		CustomSecrets []struct {
			Scope       string `json:"scope"`
			Env         string `json:"env"`
			Placeholder string `json:"placeholder"`
		} `json:"custom_secrets"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
		return "", fmt.Errorf("sbx secret ls: cannot parse the output: %w", err)
	}
	found := ""
	for _, s := range list.CustomSecrets {
		if s.Scope != sandbox || s.Env != TokenEnv {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("sbx secret ls: more than one custom secret sets %s in scope %q", TokenEnv, sandbox)
		}
		if !placeholderRE.MatchString(s.Placeholder) || strings.HasPrefix(s.Placeholder, "-") {
			return "", fmt.Errorf("sbx secret ls: unexpected placeholder %q for %s in scope %q", s.Placeholder, TokenEnv, sandbox)
		}
		found = s.Placeholder
	}
	return found, nil
}
