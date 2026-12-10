package main

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
)

// useHeadlessSecretStore gives the current test its own 0600 plaintext secret store by
// pointing XDG_STATE_HOME at the test temp directory and taking the documented headless
// opt-in. These tests drive the real enrollment and runtime paths that call
// secrets.Default(), and headless Linux CI has no Secret Service (`secret-tool`) to talk
// to; the opt-in only affects this process and the children it re-executes. Production
// behavior is unchanged: Linux still refuses a plaintext store unless an operator sets
// the variable themselves.
func useHeadlessSecretStore(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(secrets.EnvAllowPlaintextFileStore, "1")
}
