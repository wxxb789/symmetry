package gdd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Runner executes one bounded external command. Tests substitute deterministic
// fakes for native git/gh/az invocations.
type Runner interface {
	Run(ctx context.Context, dir, name string, args ...string) ([]byte, error)
}

// StdinRunner executes one external command with request payload bytes streamed
// directly over stdin, avoiding temp-file JSON artifacts on disk.
type StdinRunner interface {
	RunWithStdin(ctx context.Context, dir string, stdin io.Reader, name string, args ...string) ([]byte, error)
}

// EnvRunner executes one external command with an explicit sanitized environment.
type EnvRunner interface {
	RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error)
}

// ExecRunner runs the named binary with no shell interpolation.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return (ExecRunner{}).RunWithEnv(ctx, dir, nil, nil, name, args...)
}

// RunWithStdin implements StdinRunner.
func (ExecRunner) RunWithStdin(ctx context.Context, dir string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	return (ExecRunner{}).RunWithEnv(ctx, dir, nil, stdin, name, args...)
}

// RunWithEnv implements EnvRunner. When env is non-nil it replaces os.Environ().
func (ExecRunner) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	if env != nil {
		command.Env = append(append([]string{}, env...), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1")
	} else {
		command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1")
	}
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		// Never embed argv contents (which could carry large bodies or sensitive URLs) in errors.
		return nil, fmt.Errorf("%s failed: %w: %s", name, err, truncate(strings.TrimSpace(stderr.String()), 512))
	}
	return stdout.Bytes(), nil
}

// SanitizedIsolatedGitEnv strips ambient credential helpers, tokens, and user/system
// Git config and all transport overrides (`GIT_SSH`, `GIT_SSH_COMMAND`, `GIT_PROXY_COMMAND`,
// `GIT_CONFIG_*`, `GIT_DIR`, `GIT_WORK_TREE`) so isolated publication uses ONLY the
// freshly built allowlisted Git config and approved transport (P1-04).
func SanitizedIsolatedGitEnv(cfg *IsolatedCredentialConfig) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		switch {
		case upper == "PATH", upper == "SYSTEMROOT", upper == "COMSPEC", upper == "TMP", upper == "TEMP", upper == "WINDIR":
			env = append(env, kv)
		}
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GH_PROMPT_DISABLED=1",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	)
	if cfg != nil && len(cfg.ExtraEnv) > 0 {
		for _, kv := range cfg.ExtraEnv {
			key, _, ok := strings.Cut(kv, "=")
			if !ok {
				continue
			}
			upper := strings.ToUpper(strings.TrimSpace(key))
			// Never let ExtraEnv smuggle Git config/URL rewrites or transport hijacks (P1-04).
			if isForbiddenGitTransportEnv(upper) {
				continue
			}
			env = append(env, kv)
		}
	}
	return env
}

// SanitizedCodingTurnEnv strips ambient VCS publication credentials (`GH_TOKEN`,
// `GITHUB_TOKEN`, `AZURE_DEVOPS_EXT_PAT`, `GIT_ASKPASS`, `SSH_ASKPASS`) from coding
// turns so ordinary coding processes cannot access automation publication tokens (P1-04).
func SanitizedCodingTurnEnv(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, 0, len(base))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		// Skip empty/malformed keys (including Windows drive-relative `=C:=...` pseudo-vars
		// which `proc.StartTree` rejects as invalid environment entries).
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		upper := strings.ToUpper(key)
		switch upper {
		case "GH_TOKEN", "GITHUB_TOKEN", "AZURE_DEVOPS_EXT_PAT", "GIT_ASKPASS", "SSH_ASKPASS",
			"SYMMETRY_GDD_GITHUB_TOKEN", "SYMMETRY_GDD_AZURE_TOKEN":
			continue
		default:
			env = append(env, kv)
		}
	}
	return env
}

// SanitizedSharedGitEnv strips system/global/parameter Git config AND all transport
// override env vars (`GIT_SSH`, `GIT_SSH_COMMAND`, `GIT_PROXY_COMMAND`, `GIT_CONFIG_*`,
// `GIT_DIR`, `GIT_WORK_TREE`, `GIT_COMMON_DIR`, `GIT_EXEC_PATH`) while preserving the
// base OS environment needed by a human-granted personal push (P1-04).
func SanitizedSharedGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if isForbiddenGitTransportEnv(upper) {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GH_PROMPT_DISABLED=1",
	)
}

func isForbiddenGitTransportEnv(upper string) bool {
	return strings.HasPrefix(upper, "GIT_CONFIG") ||
		upper == "GIT_DIR" ||
		upper == "GIT_COMMON_DIR" ||
		upper == "GIT_WORK_TREE" ||
		upper == "GIT_INDEX_FILE" ||
		upper == "GIT_OBJECT_DIRECTORY" ||
		upper == "GIT_SSH" ||
		upper == "GIT_SSH_COMMAND" ||
		upper == "GIT_PROXY_COMMAND" ||
		upper == "GIT_EXEC_PATH"
}

// trimOutput returns the single trimmed command result.
func trimOutput(out []byte) string {
	return strings.TrimSpace(string(out))
}
