//go:build darwin

package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const darwinAccount = "symmetryd"

// Default returns the macOS Keychain backend (`security` CLI) unless the operator
// explicitly opts into the headless CI/test file store via SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1.
func Default() Store {
	if os.Getenv(EnvAllowPlaintextFileStore) == "1" {
		store, err := NewFileStore(DefaultDir())
		if err != nil {
			return &unavailableStore{err: err}
		}
		return store
	}
	return &darwinKeychainStore{}
}

type darwinKeychainStore struct{}

func (s *darwinKeychainStore) Set(ctx context.Context, key, secret string) error {
	// Pass the secret via `security -i` stdin so the bearer never appears in argv/ps.
	cmd := exec.CommandContext(ctx, "security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf(
		"add-generic-password -U -a %s -s %s -w %s\n",
		quoteSecurityArg(darwinAccount),
		quoteSecurityArg(key),
		quoteSecurityArg(secret),
	))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("macOS keychain set %s: %w (%s)", key, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (s *darwinKeychainStore) Get(ctx context.Context, key string) (string, bool, error) {
	cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-a", darwinAccount, "-s", key, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		// Exit code 44 is errSecItemNotFound in macOS Security.framework.
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("macOS keychain get %s: %w (%s)", key, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(stdout.String(), "\n"), true, nil
}

func (s *darwinKeychainStore) Delete(ctx context.Context, key string) error {
	cmd := exec.CommandContext(ctx, "security", "delete-generic-password", "-a", darwinAccount, "-s", key)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return nil
		}
		return fmt.Errorf("macOS keychain delete %s: %w (%s)", key, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func quoteSecurityArg(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

type unavailableStore struct{ err error }

func (s *unavailableStore) Set(context.Context, string, string) error { return s.err }
func (s *unavailableStore) Get(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (s *unavailableStore) Delete(context.Context, string) error { return s.err }
