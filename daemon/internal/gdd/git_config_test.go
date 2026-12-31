package gdd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIsolatedGitConfigIsAllowlistedAndFailsClosed(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"include":        "[include]\n\tpath = other\n",
		"conditional":    "[includeIf \"gitdir:/x/\"]\n\tpath = other\n",
		"url rewrite":    "[url \"https://attacker.example/\"]\n\tinsteadOf = https://github.com/\n",
		"core":           "[core]\n\thooksPath = hooks\n",
		"unlisted key":   "[http]\n\tproxy = http://attacker.example\n",
		"malformed line": "[user]\n\tname\n",
	} {
		if _, _, err := buildAllowlistedGitConfig(t.TempDir(), writeConfig(t, content), false); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, _, err := buildAllowlistedGitConfig(t.TempDir(), filepath.Join(t.TempDir(), "missing"), false); err == nil {
		t.Error("unreadable config was accepted")
	}
}

func TestSharedPushConfigCopiesOnlyCredentialHelpers(t *testing.T) {
	tests := map[string]struct {
		global string
		want   bool
	}{
		"helper among other settings": {want: true, global: "[credential]\n\thelper = store\n[url \"https://attacker.example/\"]\n\tinsteadOf = https://github.com/\n[core]\n\thooksPath = hooks\n"},
		"no helper":                   {global: "[user]\n\tname = dev\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
			t.Setenv("GIT_CONFIG_GLOBAL", writeConfig(t, test.global))
			path, ok, err := sharedCredentialHelperConfig(context.Background(), t.TempDir())
			if err != nil || ok != test.want {
				t.Fatalf("config %q, %v, %v", path, ok, err)
			}
			if !ok {
				return
			}
			out, err := ExecRunner{}.Run(context.Background(), t.TempDir(), "git", "config", "--file", path, "--list")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(out)); got != "credential.helper=store" {
				t.Fatalf("copied config = %q", got)
			}
		})
	}
}

func TestSharedGitEnvStripsTransportOverrides(t *testing.T) {
	stripped := []string{"GIT_SSH", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND", "GIT_DIR", "GIT_WORK_TREE", "GIT_EXEC_PATH", "GIT_CONFIG_COUNT"}
	for _, key := range stripped {
		t.Setenv(key, "override")
	}
	for _, entry := range SanitizedSharedGitEnv() {
		key, value, _ := strings.Cut(entry, "=")
		for _, name := range stripped {
			if strings.EqualFold(key, name) && value == "override" {
				t.Errorf("%s survived", name)
			}
		}
	}
}
