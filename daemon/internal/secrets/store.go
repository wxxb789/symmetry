// Package secrets stores long-lived daemon credentials outside the SQLite state file.
package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
)

// EnvAllowPlaintextFileStore explicitly enables the 0600 file store on headless POSIX
// CI/test hosts where no OS keychain daemon is available. Plaintext files are never
// chosen by default on any platform.
const EnvAllowPlaintextFileStore = "SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE"

// Store is the injectable credential backend. The production default is the OS
// credential store (Windows Credential Manager, macOS Keychain, or Linux Secret Service).
type Store interface {
	Set(ctx context.Context, key, secret string) error
	Get(ctx context.Context, key string) (string, bool, error)
	Delete(ctx context.Context, key string) error
}

// Ref binds a credential lookup reference to the exact Control URL and instance identity.
func Ref(controlURL, instanceID string) string {
	digest := sha256.Sum256([]byte(controlURL + "\n" + instanceID))
	return "symmetryd/" + hex.EncodeToString(digest[:])
}
