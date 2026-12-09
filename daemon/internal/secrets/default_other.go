//go:build !windows

package secrets

import "context"

// Default returns the owner-only file store on POSIX hosts.
func Default() Store {
	store, err := NewFileStore(DefaultDir())
	if err != nil {
		return &unavailableStore{err: err}
	}
	return store
}

type unavailableStore struct{ err error }

func (s *unavailableStore) Set(context.Context, string, string) error { return s.err }
func (s *unavailableStore) Get(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (s *unavailableStore) Delete(context.Context, string) error { return s.err }
