//go:build linux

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

const (
	linuxServiceAttr = "service"
	linuxKeyAttr     = "symmetry_ref"
	linuxServiceName = "symmetryd"
)

// Default returns the Linux Freedesktop Secret Service (`secret-tool`) backend unless
// the operator explicitly opts into the headless CI/test file store via
// SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1. Never silently defaults to plaintext on disk.
func Default() Store {
	if os.Getenv(EnvAllowPlaintextFileStore) == "1" {
		store, err := NewFileStore(DefaultDir())
		if err != nil {
			return &unavailableStore{err: err}
		}
		return store
	}
	return &linuxSecretServiceStore{}
}

type linuxSecretServiceStore struct{}

func (s *linuxSecretServiceStore) Set(ctx context.Context, key, secret string) error {
	cmd := exec.CommandContext(
		ctx,
		"secret-tool",
		"store",
		"--label=Symmetry instance credential",
		linuxServiceAttr, linuxServiceName,
		linuxKeyAttr, key,
	)
	cmd.Stdin = strings.NewReader(secret)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("linux secret-service set %s (set %s=1 only for headless CI/test): %w (%s)",
			key, EnvAllowPlaintextFileStore, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (s *linuxSecretServiceStore) Get(ctx context.Context, key string) (string, bool, error) {
	cmd := exec.CommandContext(
		ctx,
		"secret-tool",
		"lookup",
		linuxServiceAttr, linuxServiceName,
		linuxKeyAttr, key,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		// secret-tool exits 1 with empty stderr when no matching item exists.
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && strings.TrimSpace(stderr.String()) == "" {
			return "", false, nil
		}
		return "", false, fmt.Errorf("linux secret-service get %s: %w (%s)", key, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 {
		return "", false, nil
	}
	return strings.TrimSuffix(stdout.String(), "\n"), true, nil
}

func (s *linuxSecretServiceStore) Delete(ctx context.Context, key string) error {
	cmd := exec.CommandContext(
		ctx,
		"secret-tool",
		"clear",
		linuxServiceAttr, linuxServiceName,
		linuxKeyAttr, key,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("linux secret-service delete %s: %w (%s)", key, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

type unavailableStore struct{ err error }

func (s *unavailableStore) Set(context.Context, string, string) error { return s.err }
func (s *unavailableStore) Get(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (s *unavailableStore) Delete(context.Context, string) error { return s.err }
