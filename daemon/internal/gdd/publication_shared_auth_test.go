package gdd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// P2: A shared human-granted HTTPS push must re-materialize ONLY the operator's
// credential helpers, never ambient URL rewrites, hooks, or include directives.
func TestSharedCredentialHelperConfigCopiesOnlyHelpers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	ambient := filepath.Join(home, ".gitconfig")
	body := "[credential]\n\thelper = manager-core\n" +
		"[credential \"https://github.com\"]\n\thelper = !printf token\n" +
		"[url \"https://evil.example\"]\n\tinsteadOf = https://github.com\n" +
		"[core]\n\thooksPath = /tmp/hooks\n"
	if err := os.WriteFile(ambient, []byte(body), 0o600); err != nil {
		t.Fatalf("write ambient gitconfig: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", ambient)
	emptySystem := filepath.Join(home, "system.gitconfig")
	if err := os.WriteFile(emptySystem, nil, 0o600); err != nil {
		t.Fatalf("write empty system config: %v", err)
	}
	t.Setenv("GIT_CONFIG_SYSTEM", emptySystem)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	root := t.TempDir()
	path, ok, err := sharedCredentialHelperConfig(context.Background(), root)
	if err != nil {
		t.Fatalf("shared credential helper config: %v", err)
	}
	if !ok || path == "" {
		t.Fatal("expected the ambient credential helpers to be materialized")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read materialized config: %v", err)
	}
	got := string(raw)
	for _, want := range []string{"helper = manager-core", "\"https://github.com\""} {
		if !strings.Contains(got, want) {
			t.Fatalf("materialized config missing %q:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{"insteadOf", "hooksPath", "url"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("materialized config must not copy %q:\n%s", forbidden, got)
		}
	}

	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty config: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	if _, ok, err := sharedCredentialHelperConfig(context.Background(), t.TempDir()); err != nil || ok {
		t.Fatalf("empty ambient config must report no helper, got ok=%v err=%v", ok, err)
	}
}
