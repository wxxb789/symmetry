package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FileStore keeps secrets in 0600 files inside a 0700 directory. It is the fallback
// backend for POSIX hosts and headless tests where no OS credential store is available.
type FileStore struct{ dir string }

// NewFileStore creates the credential directory with owner-only permissions.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, errors.New("secrets directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create secrets directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("restrict secrets directory: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

func (s *FileStore) Set(_ context.Context, key, secret string) error {
	return s.write(s.path(key), key, secret)
}

func (s *FileStore) write(path, key, secret string) error {
	temp, err := os.CreateTemp(s.dir, ".secret-*")
	if err != nil {
		return err
	}
	name := temp.Name()

	if _, err := temp.WriteString(key + "\n" + secret); err != nil {
		_ = temp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

func (s *FileStore) Get(_ context.Context, key string) (string, bool, error) {
	content, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}

	storedKey, secret, found := strings.Cut(string(content), "\n")
	if !found || storedKey != key {
		return "", false, errors.New("secret file does not belong to the requested reference")
	}
	return secret, true, nil
}

func (s *FileStore) Delete(_ context.Context, key string) error {
	err := os.Remove(s.path(key))
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *FileStore) path(key string) string {
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(s.dir, hex.EncodeToString(digest[:]))
}

// DefaultDir is the daemon credential directory used by the file-store fallback.
func DefaultDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = os.Getenv("LOCALAPPDATA")
	}
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return filepath.Join(os.TempDir(), "symmetry", "v2", "secrets")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "symmetry", "v2", "secrets")
}
