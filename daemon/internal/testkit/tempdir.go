package testkit

import (
	"os"
	"testing"
)

// PrivateTempDir is t.TempDir with mode 0700 on Unix. TempDir takes its mode
// from the umask, and a group-writable directory is refused above state. On
// Windows the ACL is left as inherited, so callers put state in a subdirectory
// for the guard to create.
func PrivateTempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
