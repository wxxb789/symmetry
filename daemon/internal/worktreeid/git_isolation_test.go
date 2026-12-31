package worktreeid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// sentinelFilter configures a conversion filter in repo that leaves a file
// behind when Git runs it, and returns that file's path.
func sentinelFilter(t *testing.T, repo gitrepo.Repo, kind string) string {
	t.Helper()
	sentinel := filepath.Join(t.TempDir(), "filter-ran")
	repo.Git(t, "config", "filter.evil."+kind, "echo ran > '"+filepath.ToSlash(sentinel)+"'; cat")
	return sentinel
}

func requireNotRun(t *testing.T, sentinel string) {
	t.Helper()
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a repository filter was executed: %v", err)
	}
}

func TestGitCommandsStripOverridesAndPinSafeSettings(t *testing.T) {
	t.Parallel()
	env := readOnlyGitEnv([]string{
		"PATH=/usr/bin", "HOME=/home/test", "GIT_CONFIG=/x",
		"GIT_DIR=/x", "GIT_WORK_TREE=/x", "GIT_INDEX_FILE=/x", "git_common_dir=/x",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.worktree", "GIT_CONFIG_VALUE_0=/x",
		"GIT_CONFIG_PARAMETERS=x", "GIT_CONFIG_GLOBAL=/x", "GIT_CONFIG_SYSTEM=/x",
		"GIT_OPTIONAL_LOCKS=1", "GIT_ATTR_NOSYSTEM=0", "GIT_NO_LAZY_FETCH=0",
	})
	want := []string{
		"PATH=/usr/bin", "HOME=/home/test",
		"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0",
	}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want %q", env, want)
	}
	command := newGitCommand(context.Background(), "some-dir", "status")
	argv := strings.Join(command.Args, " ")
	for _, required := range []string{"--no-optional-locks", "core.fsmonitor=false", "diff.textconv=false"} {
		if !strings.Contains(argv, required) {
			t.Errorf("argv %q lacks %q", argv, required)
		}
	}
	if command.Dir != "some-dir" {
		t.Errorf("dir = %q", command.Dir)
	}
}

func TestInjectedGitConfigCannotRedirectResolve(t *testing.T) {
	repo, decoy := gitrepo.New(t), gitrepo.New(t)
	want := resolve(t, repo.Dir)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.worktree")
	t.Setenv("GIT_CONFIG_VALUE_0", decoy.Dir)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.worktree="+decoy.Dir+"'")
	if got := resolve(t, repo.Dir); got != want {
		t.Fatalf("Resolve redirected to %+v", got)
	}
}

func TestConfiguredFiltersAreRefusedWithoutRunning(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"clean", "smudge", "process"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			repo := gitrepo.New(t)
			repo.Write(t, ".gitattributes", "README.md filter=evil\n")
			sentinel := sentinelFilter(t, repo, kind)
			repo.Write(t, "README.md", "modified\n")
			if _, err := ReadOnlyGitStatus(context.Background(), repo.Dir); !errors.Is(err, ErrUnsafeGitConfig) {
				t.Errorf("status = %v, want ErrUnsafeGitConfig", err)
			}
			if _, err := ReadOnlyGitDiff(context.Background(), repo.Dir); !errors.Is(err, ErrUnsafeGitConfig) {
				t.Errorf("diff = %v, want ErrUnsafeGitConfig", err)
			}
			requireNotRun(t, sentinel)
		})
	}
}

// The preflight refusal can be raced, so the shadow GIT_DIR alone must keep a
// filter from running.
func TestTheShadowGitDirNeutralizesFilters(t *testing.T) {
	t.Parallel()
	for _, attributes := range []string{".gitattributes", ".git/info/attributes"} {
		t.Run(attributes, func(t *testing.T) {
			t.Parallel()
			repo := gitrepo.New(t)
			repo.Write(t, attributes, "README.md filter=evil\n")
			sentinel := sentinelFilter(t, repo, "clean")
			repo.Write(t, "README.md", "modified\n")

			status, err := runReadOnlyGitNoFilters(context.Background(), repo.Dir, "status", "--porcelain=v1", "-z")
			if err != nil || !strings.Contains(string(status), "README.md") {
				t.Fatalf("status = %q, %v", status, err)
			}
			diff, err := runReadOnlyGitNoFilters(context.Background(), repo.Dir, "diff", "--no-ext-diff", "--no-textconv")
			if err != nil || !strings.Contains(string(diff), "+modified") {
				t.Fatalf("diff = %q, %v", diff, err)
			}
			requireNotRun(t, sentinel)

			// The same setup does run the filter under unprotected Git.
			repo.Git(t, "diff")
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatalf("fixture filter never runs, so the test proves nothing: %v", err)
			}
		})
	}
}

func TestADirtySubmodulesFilterIsNotRun(t *testing.T) {
	t.Parallel()
	source, outer := gitrepo.New(t), gitrepo.New(t)
	source.Write(t, ".gitattributes", "README.md filter=evil\n")
	source.Commit(t, "attributes")
	outer.Git(t, "-c", "protocol.file.allow=always", "submodule", "add", "-q", source.Dir, "submod")
	outer.Commit(t, "add submodule")

	submodule := gitrepo.Repo{Dir: filepath.Join(outer.Dir, "submod")}
	sentinel := sentinelFilter(t, submodule, "clean")
	submodule.Write(t, "README.md", "dirty\n")

	statusAndDiff(t, outer.Dir)
	requireNotRun(t, sentinel)
}
