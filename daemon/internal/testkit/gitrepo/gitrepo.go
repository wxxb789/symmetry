// Package gitrepo provides throwaway Git repositories for tests. It is test
// infrastructure and must not be imported by production code.
//
// One template repository per object format (branch main, one commit of
// README.md) is built per test process and held in memory, so a new repository costs a few file writes
// instead of several git processes.
package gitrepo

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Repo is one repository owned by one test.
type Repo struct {
	// Dir is the symlink-resolved top level of the checkout.
	Dir string
}

// Limit bounds how many tests of one package drive Git in bulk at once:
// production bounds the evidence capture after a stop by a wall-clock grace
// that an oversubscribed host cannot meet.
type Limit chan struct{}

// Acquire holds one slot until the test ends; a test takes at most one.
func (l Limit) Acquire(t testing.TB) {
	l <- struct{}{}
	t.Cleanup(func() { <-l })
}

// New returns a clean SHA-1 repository in its own temporary directory.
func New(t testing.TB) Repo {
	t.Helper()
	return clone(t, sha1Template)
}

// NewSHA256 is New with the sha256 object format.
func NewSHA256(t testing.TB) Repo {
	t.Helper()
	return clone(t, sha256Template)
}

// IsolateEnv hides the host's system and global Git config from Git started by
// the code under test, as the helpers already do for themselves. It uses
// t.Setenv, so the test cannot be parallel.
func IsolateEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
}

func clone(t testing.TB, template func() (map[string][]byte, error)) Repo {
	t.Helper()
	files, err := template()
	if err != nil {
		t.Fatalf("build git template: %v", err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		if err := writeFile(filepath.Join(dir, rel), content); err != nil {
			t.Fatal(err)
		}
	}
	return Repo{Dir: dir}
}

// Git runs one git command in the checkout and returns its trimmed stdout.
func (r Repo) Git(t testing.TB, args ...string) string {
	t.Helper()
	out, err := run(r.Dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Write creates or replaces a file, leaving the checkout dirty.
func (r Repo) Write(t testing.TB, rel, content string) {
	t.Helper()
	if err := writeFile(filepath.Join(r.Dir, filepath.FromSlash(rel)), []byte(content)); err != nil {
		t.Fatal(err)
	}
}

// Commit stages every change, commits it and returns the new HEAD.
func (r Repo) Commit(t testing.TB, message string) string {
	t.Helper()
	r.Git(t, "add", "-A")
	r.Git(t, "commit", "-q", "-m", message)
	return r.Head(t)
}

// Head returns the commit id of HEAD.
func (r Repo) Head(t testing.TB) string {
	t.Helper()
	return r.Git(t, "rev-parse", "HEAD")
}

var (
	sha1Template   = sync.OnceValues(func() (map[string][]byte, error) { return build("sha1") })
	sha256Template = sync.OnceValues(func() (map[string][]byte, error) { return build("sha256") })
)

func build(objectFormat string) (map[string][]byte, error) {
	dir, err := os.MkdirTemp("", "symmetry-git-template-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	if err := writeFile(filepath.Join(dir, "README.md"), []byte("template\n")); err != nil {
		return nil, err
	}
	// The identity and checkout settings are repository-local so that git run by
	// the code under test behaves the same as git run by the helpers. Automatic
	// maintenance is off: a commit would otherwise start a detached maintenance
	// process whose lock files appear and vanish while the template is read.
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", "--template=", "--object-format=" + objectFormat},
		{"config", "user.name", "Symmetry Test"},
		{"config", "user.email", "test@example.invalid"},
		{"config", "core.autocrlf", "false"},
		{"config", "commit.gpgsign", "false"},
		{"config", "maintenance.auto", "false"},
		{"config", "gc.auto", "0"},
		{"add", "-A"},
		{"commit", "-q", "-m", "initial"},
	} {
		if _, err := run(dir, args...); err != nil {
			return nil, err
		}
	}

	files := map[string][]byte{}
	err = fs.WalkDir(os.DirFS(dir), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(filepath.Join(dir, path))
		files[filepath.FromSlash(path)] = content
		return err
	})
	return files, err
}

func writeFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Git marks objects read-only; keep copies writable so cleanup succeeds.
	return os.WriteFile(path, content, 0o600)
}

func run(dir string, args ...string) (string, error) {
	command := exec.Command("git", args...)
	command.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return "", &gitError{args: args, stderr: stderr.String(), err: err}
	}
	return strings.TrimSpace(stdout.String()), nil
}

type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	return "git " + strings.Join(e.args, " ") + ": " + e.err.Error() + ": " + e.stderr
}

func (e *gitError) Unwrap() error { return e.err }
