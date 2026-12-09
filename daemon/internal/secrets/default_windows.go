//go:build windows

package secrets

// Default returns the Windows Credential Manager backend.
func Default() Store { return credentialStore{} }
