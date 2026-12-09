//go:build !windows && !darwin && !linux

package secrets

import (
	"context"
	"errors"
	"os"
)

// Default requires an explicit opt-in (`SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1`) on
// platforms without a native OS keychain backend; it never silently falls back to plaintext.
func Default() Store {
	if os.Getenv(EnvAllowPlaintextFileStore) == "1" {
		store, err := NewFileStore(DefaultDir())
		if err != nil {
			return &unavailableStore{err: err}
		}
		return store
	}
	return &unavailableStore{err: errors.New("no OS keychain backend on this platform; set SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1 only for headless CI/test")}
}

type unavailableStore struct{ err error }

func (s *unavailableStore) Set(context.Context, string, string) error { return s.err }
func (s *unavailableStore) Get(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (s *unavailableStore) Delete(context.Context, string) error { return s.err }
