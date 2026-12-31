package gdd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func materialize(t *testing.T, repo gitrepo.Repo) *Checkout {
	t.Helper()
	checkout, err := Materialize(context.Background(), ExecRunner{}, repo.Dir, "run-1", repo.Head(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := checkout.Cleanup(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return checkout
}

func TestSnapshotHoldsTheExactCommittedBytesReadOnly(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	files := map[string]string{
		".gitattributes": "ignored.txt export-ignore\nsubst.txt export-subst\ncrlf.txt text eol=crlf\n",
		"ignored.txt":    "still exported\n",
		"subst.txt":      "$Format:%H$\n",
		"crlf.txt":       "lf\nonly\n",
	}
	for path, content := range files {
		repo.Write(t, path, content)
	}
	subject := repo.Commit(t, "attributes")
	repo.Write(t, "dirty.txt", "drift\n")
	if _, err := Materialize(context.Background(), ExecRunner{}, repo.Dir, "run-1", subject); err == nil {
		t.Fatal("materialized a dirty source")
	}
	if err := os.Remove(filepath.Join(repo.Dir, "dirty.txt")); err != nil {
		t.Fatal(err)
	}

	checkout := materialize(t, repo)
	for path, content := range files {
		full := filepath.Join(checkout.Path, path)
		if got, err := os.ReadFile(full); err != nil || string(got) != content {
			t.Errorf("%s = %q, %v", path, got, err)
		}
		if info, err := os.Stat(full); err != nil || info.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s is writable: %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(checkout.Path, ".git"), filepath.Join(filepath.Dir(checkout.Path), "index")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists: %v", path, err)
		}
	}
	if err := checkout.Verify(context.Background(), subject); err != nil {
		t.Fatal(err)
	}
	if err := checkout.Verify(context.Background(), movedOID); !errors.Is(err, ErrHeadMismatch) {
		t.Fatalf("another subject: %v", err)
	}
	if err := os.WriteFile(filepath.Join(checkout.ScratchDir, "out"), nil, 0o600); err != nil {
		t.Fatalf("scratch is not writable: %v", err)
	}
}

// spyEnvRunner records the environment and runs a stand-in for the command.
type spyEnvRunner struct {
	env []string
	run func(dir string) error
}

func (s *spyEnvRunner) RunWithEnv(_ context.Context, dir string, env []string, _ io.Reader, _ string, _ ...string) ([]byte, error) {
	s.env = slices.Clone(env)
	if s.run != nil {
		return nil, s.run(dir)
	}
	return nil, nil
}

func TestReadOnlyCommandsCannotReachOrMutateGit(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	subject := repo.Head(t)
	checkout := materialize(t, repo)

	if _, err := checkout.RunReadOnlyWithEnv(context.Background(), subject, ExecRunner{}, nil, "git", "tag", "escaped"); err == nil {
		t.Fatal("git tag succeeded in the snapshot")
	}
	if tags := repo.Git(t, "tag"); tags != "" {
		t.Fatalf("source repository was mutated: %s", tags)
	}
	// A command that succeeds shows the refusal above is git's, not the runner's.
	child := childproc.Argv(t, childproc.Script{Stdout: "ran"})
	if out, err := checkout.RunReadOnlyWithEnv(context.Background(), subject, ExecRunner{}, nil, child[0], child[1:]...); err != nil || string(out) != "ran" {
		t.Fatalf("out %q, %v", out, err)
	}

	spy := &spyEnvRunner{}
	extra := []string{
		"SYMMETRY_FROZEN_CHECK_POLICY_PATH=policy", "GIT_DIR=escape", "git_config_count=1",
		"GIT_SSH_COMMAND=escape", "GIT_WORK_TREE=escape", "not-a-pair",
		"GH_TOKEN=escape", "symmetry_gdd_azure_token=escape",
	}
	if _, err := checkout.RunReadOnlyWithEnv(context.Background(), subject, spy, extra, "gate"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(spy.env, extra[0]) || !slices.Contains(spy.env, "GIT_DIR="+os.DevNull) {
		t.Fatalf("env lacks the binding or the git detachment: %q", spy.env)
	}
	for _, forbidden := range extra[1:] {
		if slices.Contains(spy.env, forbidden) {
			t.Errorf("%s reached the command", forbidden)
		}
	}
}

// Not parallel: the credentials must be ambient in the daemon.
func TestSnapshotCommandEnvsCarryNoVCSCredentials(t *testing.T) {
	keys := []string{
		"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		"AZURE_DEVOPS_EXT_PAT", "SYMMETRY_GDD_GITHUB_TOKEN", "SYMMETRY_GDD_AZURE_TOKEN",
	}
	for _, key := range keys {
		t.Setenv(key, "secret")
	}
	for _, kv := range append((&Checkout{}).ReviewEnv(), sanitizedGitPlumbingEnv("git-dir", "")...) {
		if key, value, _ := strings.Cut(kv, "="); value == "secret" && slices.Contains(keys, strings.ToUpper(key)) {
			t.Errorf("%s reached a snapshot command environment", key)
		}
	}
}

func TestReadOnlyRunReportsAMutatedSnapshot(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	checkout := materialize(t, repo)
	spy := &spyEnvRunner{run: func(dir string) error {
		// A command can restore the directory write bit that guards the snapshot.
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
		defer os.Chmod(dir, 0o500)
		return os.WriteFile(filepath.Join(dir, "planted"), nil, 0o400)
	}}
	_, err := checkout.RunReadOnlyWithEnv(context.Background(), repo.Head(t), spy, nil, "gate")
	if err == nil || !strings.Contains(err.Error(), "mutated") {
		t.Fatalf("err = %v", err)
	}
	if _, err := checkout.RunReadOnlyWithEnv(context.Background(), repo.Head(t), nil, nil, "gate"); err == nil {
		t.Fatal("ran without a runner")
	}
	var missing *Checkout
	if _, err := missing.RunReadOnlyWithEnv(context.Background(), repo.Head(t), spy, nil, "gate"); err == nil {
		t.Fatal("ran without a checkout")
	}
}

type recordingRunner struct{ calls []commandCall }

func (r *recordingRunner) Run(_ context.Context, _, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, commandCall{name: name, args: args})
	return nil, nil
}

func TestCleanupRemovesTheSnapshotDespiteACancelledContext(t *testing.T) {
	t.Parallel()
	checkout := materialize(t, gitrepo.New(t))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := checkout.Cleanup(cancelled); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(checkout.Path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner root survived: %v", err)
	}
}

func TestCleanupUnregistersALinkedWorktreeWhosePathIsGone(t *testing.T) {
	t.Parallel()
	runner := &recordingRunner{}
	root := t.TempDir()
	path := filepath.Join(root, "owner", "subject")
	checkout := &Checkout{Path: path, ownerRoot: filepath.Join(root, "owner"), runner: runner, registeredWorktree: true}
	if err := checkout.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 || !slices.Equal(runner.calls[0].args, []string{"worktree", "remove", "--force", path}) {
		t.Fatalf("calls = %+v", runner.calls)
	}
}
