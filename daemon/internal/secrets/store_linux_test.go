package secrets_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
)

// fakeSecretTool puts a `secret-tool` on PATH that keeps one file per
// reference and logs its arguments. It returns the log path. FAKE_EXIT and
// FAKE_STDERR make it fail instead.
func fakeSecretTool(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	const script = `#!/bin/sh
dir=${0%/*}
printf '%s\n' "$*" >>"$dir/argv"
if [ -n "$FAKE_EXIT" ]; then
	printf '%s' "$FAKE_STDERR" >&2
	exit "$FAKE_EXIT"
fi
for key; do :; done
item="$dir/item-${key##*/}"
case $1 in
store) cat >"$item" ;;
lookup) [ -f "$item" ] || exit 1; cat "$item" ;;
clear) rm -f "$item" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "secret-tool"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return filepath.Join(dir, "argv")
}

// Not parallel: these tests set PATH and the store selection variable.
func TestDefaultStoreKeepsSecretsInTheSecretService(t *testing.T) {
	argv := fakeSecretTool(t)
	t.Setenv(secrets.EnvAllowPlaintextFileStore, "")

	assertStoreLifecycle(t, secrets.Ref("https://control.example", "instance-1"), secrets.Default)

	logged, err := os.ReadFile(argv)
	if err != nil || !strings.Contains(string(logged), "store ") {
		t.Fatalf("secret-tool calls = %q, %v", logged, err)
	}
	if strings.Contains(string(logged), "-token") {
		t.Fatalf("a secret reached argv: %q", logged)
	}
}

func TestSecretServiceFailureIsNeverReportedAsAMissingSecret(t *testing.T) {
	fakeSecretTool(t)
	t.Setenv(secrets.EnvAllowPlaintextFileStore, "")
	ctx := context.Background()
	for name, failure := range map[string]struct{ exit, stderr string }{
		"locked collection": {"1", "cannot unlock the collection"},
		"other exit status": {"2", ""},
	} {
		t.Setenv("FAKE_EXIT", failure.exit)
		t.Setenv("FAKE_STDERR", failure.stderr)
		store := secrets.Default()
		if _, found, err := store.Get(ctx, "ref"); err == nil || found || !strings.Contains(err.Error(), failure.stderr) {
			t.Errorf("%s: Get = %v, %v", name, found, err)
		}
		if err := store.Set(ctx, "ref", "secret"); err == nil {
			t.Errorf("%s: Set succeeded", name)
		}
		if err := store.Delete(ctx, "ref"); err == nil {
			t.Errorf("%s: Delete succeeded", name)
		}
	}
}

func TestDefaultStoreUsesPlaintextFilesOnlyWhenOptedIn(t *testing.T) {
	argv := fakeSecretTool(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(secrets.EnvAllowPlaintextFileStore, "1")

	if err := secrets.Default().Set(context.Background(), "ref", "secret"); err != nil {
		t.Fatal(err)
	}

	singleFile(t, filepath.Join(state, "symmetry", "v2", "secrets"))
	if _, err := os.Stat(argv); !os.IsNotExist(err) {
		t.Fatalf("secret-tool was called: %v", err)
	}
}
