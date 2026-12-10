package gdd

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type scriptedRunner struct {
	t      *testing.T
	calls  [][]string
	envs   [][]string
	stdins [][]byte
	run    func(name string, args []string) ([]byte, error)
}

func (r *scriptedRunner) Run(_ context.Context, dir, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{dir, name}, args...))
	if r.run == nil {
		return nil, nil
	}
	return r.run(name, args)
}

func (r *scriptedRunner) RunWithStdin(ctx context.Context, dir string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	return r.RunWithEnv(ctx, dir, nil, stdin, name, args...)
}

func (r *scriptedRunner) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	var data []byte
	if stdin != nil {
		var err error
		data, err = io.ReadAll(stdin)
		if err != nil {
			r.t.Fatalf("read stdin: %v", err)
		}
	}
	r.envs = append(r.envs, env)
	r.stdins = append(r.stdins, data)
	return r.Run(ctx, dir, name, args...)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "Test")
	git(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "README.md")
	git(t, dir, "commit", "-m", "initial")
	return dir
}

func TestCheckpointCommitsOnlyConsentedPathsAndNeverOverwritesExistingBranch(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "deliverable.txt"), []byte("consented\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "unconsented.tmp"), []byte("secret-scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/0017", "checkpoint", []string{"deliverable.txt"})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := ValidateOID(oid); err != nil {
		t.Fatalf("invalid oid %q: %v", oid, err)
	}

	committedFiles := git(t, repo, "show", "--pretty=format:", "--name-only", oid)
	if strings.TrimSpace(committedFiles) != "deliverable.txt" {
		t.Fatalf("committed files = %q, want only deliverable.txt", committedFiles)
	}
	// Unconsented file must remain untracked, not committed.
	status := git(t, repo, "status", "--porcelain=v1")
	if !strings.Contains(status, "?? unconsented.tmp") {
		t.Fatalf("expected unconsented.tmp to stay untracked, status=%q", status)
	}

	// Attempting to checkpoint onto an already-existing branch MUST fail closed (no `checkout -B`).
	_, err = Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/0017", "overwrite", []string{"deliverable.txt"})
	if !errors.Is(err, ErrBranchExists) {
		t.Fatalf("expected ErrBranchExists, got %v", err)
	}

	// Pre-existing staged unrelated file must be rejected instead of silently absorbed.
	if err := os.WriteFile(filepath.Join(repo, "staged_other.txt"), []byte("unrelated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "staged_other.txt")
	if _, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/0018", "checkpoint", []string{"deliverable.txt"}); err == nil {
		t.Fatal("expected rejection when unrelated file is already staged")
	}

	// P1-03: Pathspec globs/wildcards and directories MUST be rejected!
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "child.txt"), []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"*.txt", ":(glob)*.txt", "sub"} {
		if _, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/bad-spec", "checkpoint", []string{bad}); err == nil {
			t.Fatalf("expected pathspec/directory %q to be rejected", bad)
		}
	}
}

func TestCheckpointHandlesSpacesAndUnicodePathsWithNulDiffTree(t *testing.T) {
	repo := newRepo(t)
	spaced := "dir with spaces/file name café.txt"
	if err := os.MkdirAll(filepath.Join(repo, "dir with spaces"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(spaced)), []byte("unicode-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// P1-03: Pre-stage the consented Unicode/spaced path BEFORE calling Checkpoint to prove
	// the pre-check uses the same NUL-delimited unquoted parser (`core.quotepath=false`, `-z`)!
	git(t, repo, "add", "--", spaced)

	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/unicode", "unicode checkpoint", []string{spaced})
	if err != nil {
		t.Fatalf("checkpoint spaced/unicode path: %v", err)
	}
	if err := ValidateOID(oid); err != nil {
		t.Fatalf("invalid oid %q: %v", oid, err)
	}
}

func TestCheckoutRunReadOnlyDetachesParentGitMetadata(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/ro-exec", "freeze", []string{"a.txt"})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-ro-exec", oid)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer func() {
		if cErr := checkout.Cleanup(context.Background()); cErr != nil {
			t.Fatalf("cleanup: %v", cErr)
		}
	}()

	// Running a git write command under RunReadOnly MUST fail because GIT_DIR is detached to /dev/null!
	if _, err := checkout.RunReadOnly(context.Background(), oid, "git", "tag", "should-not-write"); err == nil {
		t.Fatal("expected git mutation inside RunReadOnly to fail with detached GIT_DIR")
	}
	// P1-03: Self-contained archive snapshot MUST have ZERO `.git` file/dir and ZERO
	// `.git-pointer-stash` anywhere in ownerRoot — prove this WITHOUT setting GIT_DIR!
	if _, err := os.Lstat(filepath.Join(checkout.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ZERO .git entry in materialized snapshot, got stat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(checkout.ownerRoot, ".git-pointer-stash")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ZERO .git-pointer-stash in ownerRoot, got stat err=%v", err)
	}
	// Run plain `git -C <checkout.Path> rev-parse --git-dir` with NO GIT_DIR override (clean env):
	// MUST fail because there is no reachable Git pointer in or above the snapshot!
	probe := exec.Command("git", "-C", checkout.Path, "rev-parse", "--git-dir")
	probe.Env = []string{"PATH=" + os.Getenv("PATH"), "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "GIT_CEILING_DIRECTORIES=" + checkout.ownerRoot}
	if out, err := probe.CombinedOutput(); err == nil {
		t.Fatalf("expected plain git rev-parse without GIT_DIR override to fail, got %q", string(out))
	}
	// Parent repo must NOT contain the tag!
	tags := git(t, repo, "tag", "-l")
	if strings.Contains(tags, "should-not-write") {
		t.Fatalf("parent repo was mutated by read-only review command: tags=%q", tags)
	}

	// P1-03: Prove `registeredWorktree == true` still invokes `git worktree remove` in Cleanup
	// even when checkout.Path was already removed!
	var removeCalled bool
	spy := &scriptedRunner{
		t: t,
		run: func(name string, args []string) ([]byte, error) {
			if name == "git" && strings.Contains(strings.Join(args, " "), "worktree remove --force") {
				removeCalled = true
			}
			return nil, nil
		},
	}
	missingRoot := t.TempDir()
	regCheckout := &Checkout{
		Path:               filepath.Join(missingRoot, "already-deleted"),
		ownerRoot:          missingRoot,
		runner:             spy,
		sourceDir:          repo,
		registeredWorktree: true,
	}
	if err := regCheckout.Cleanup(context.Background()); err != nil {
		t.Fatalf("registered worktree cleanup: %v", err)
	}
	if !removeCalled {
		t.Fatal("expected Cleanup to invoke git worktree remove when registeredWorktree=true even if checkout.Path is absent")
	}
}

func TestMaterializePreservesExactTrackedBytesIgnoringGitAttributesExportRules(t *testing.T) {
	repo := newRepo(t)
	attrs := "excluded.txt export-ignore\nsubstituted.txt export-subst\n"
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte(attrs), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "excluded.txt"), []byte("must-be-present\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "substituted.txt"), []byte("literal=$Format:%H$\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/attrs", "freeze attrs", []string{
		".gitattributes", "excluded.txt", "substituted.txt",
	})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-attrs", oid)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer func() {
		if cErr := checkout.Cleanup(context.Background()); cErr != nil {
			t.Fatalf("cleanup: %v", cErr)
		}
	}()

	if _, err := os.Lstat(filepath.Join(checkout.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ZERO .git entry in materialized snapshot, got err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(checkout.ownerRoot, "tmp-subject.index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temporary index file deleted immediately, got err=%v", err)
	}
	exclBytes, err := os.ReadFile(filepath.Join(checkout.Path, "excluded.txt"))
	if err != nil {
		t.Fatalf("excluded.txt MUST be present despite export-ignore: %v", err)
	}
	if string(exclBytes) != "must-be-present\n" {
		t.Fatalf("excluded.txt bytes = %q, want %q", string(exclBytes), "must-be-present\n")
	}
	substBytes, err := os.ReadFile(filepath.Join(checkout.Path, "substituted.txt"))
	if err != nil {
		t.Fatalf("read substituted.txt: %v", err)
	}
	if string(substBytes) != "literal=$Format:%H$\n" {
		t.Fatalf("substituted.txt MUST retain literal $Format:%%H$ despite export-subst; got %q", string(substBytes))
	}
}

func TestMaterializePreservesRawCommittedLFBytesIgnoringGitAttributesTextEolCrlf(t *testing.T) {
	// P1-03 native Git EOL witness: commit tracked.txt with raw LF bytes (`one\ntwo\n`)
	// plus `.gitattributes` containing `* text eol=crlf` and prove Materialize emits
	// exact raw LF bytes `6f 6e 65 0a 74 77 6f 0a` (ZERO CRLF conversion, ZERO `.git`).
	repo := newRepo(t)
	git(t, repo, "config", "core.safecrlf", "false")
	rawLF := []byte{0x6f, 0x6e, 0x65, 0x0a, 0x74, 0x77, 0x6f, 0x0a} // "one\ntwo\n"
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), rawLF, 0o644); err != nil {
		t.Fatal(err)
	}
	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/eol-raw", "freeze raw lf", []string{
		".gitattributes", "tracked.txt",
	})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// Double-check the committed blob in git is indeed exact LF bytes.
	committedBlob, err := exec.Command("git", "-C", repo, "cat-file", "blob", oid+":tracked.txt").Output()
	if err != nil {
		t.Fatalf("cat-file blob: %v", err)
	}
	if string(committedBlob) != string(rawLF) {
		t.Fatalf("committed blob bytes = %x, want %x", committedBlob, rawLF)
	}

	checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-eol-raw", oid)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	defer func() {
		if cErr := checkout.Cleanup(context.Background()); cErr != nil {
			t.Fatalf("cleanup: %v", cErr)
		}
	}()

	if _, err := os.Lstat(filepath.Join(checkout.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ZERO .git entry in materialized snapshot, got err=%v", err)
	}
	got, err := os.ReadFile(filepath.Join(checkout.Path, "tracked.txt"))
	if err != nil {
		t.Fatalf("read materialized tracked.txt: %v", err)
	}
	if string(got) != string(rawLF) {
		t.Fatalf("materialized tracked.txt bytes = %x, want exact raw LF %x (gitattributes eol=crlf leaked!)", got, rawLF)
	}
}

func TestMaterializeEnforcesCleanSourceDetachedReadOnlyAndScopedCleanup(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oid, err := Checkpoint(context.Background(), ExecRunner{}, repo, "symmetry/gdd/clean", "freeze", []string{"file.txt"})
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// Dirty source repository MUST be rejected at freeze boundary.
	if err := os.WriteFile(filepath.Join(repo, "drift.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Materialize(context.Background(), ExecRunner{}, repo, "run-dirty", oid); err == nil {
		t.Fatal("expected dirty source repository to be rejected")
	}
	if err := os.Remove(filepath.Join(repo, "drift.txt")); err != nil {
		t.Fatal(err)
	}

	checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-readonly", oid)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if checkout.ScratchDir == "" {
		t.Fatal("expected isolated writable scratch directory")
	}
	// Scratch dir is writable for isolated test outputs while checkout files are read-only.
	if err := os.WriteFile(filepath.Join(checkout.ScratchDir, "gate.log"), []byte("ok\n"), 0o600); err != nil {
		t.Fatalf("scratch dir should be writable: %v", err)
	}

	info, err := os.Stat(filepath.Join(checkout.Path, "file.txt"))
	if err != nil {
		t.Fatalf("stat file.txt: %v", err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected read-only file mode, got %o", info.Mode().Perm())
	}

	if err := checkout.Verify(context.Background(), oid); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// Cleanup works even if caller's context is already canceled!
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := checkout.Cleanup(canceledCtx); err != nil {
		t.Fatalf("cleanup under canceled ctx: %v", err)
	}
	if _, err := os.Stat(checkout.ownerRoot); !os.IsNotExist(err) {
		t.Fatalf("expected disposable checkout root %s removed, stat err = %v", checkout.ownerRoot, err)
	}
}

func TestMaterializeRejectsUnsafeIdentifiers(t *testing.T) {
	if _, err := Materialize(context.Background(), ExecRunner{}, t.TempDir(), "../escape", strings.Repeat("a", 40)); err == nil {
		t.Fatal("expected invalid run id rejection")
	}
	if _, err := Materialize(context.Background(), ExecRunner{}, t.TempDir(), "run-1", "not-a-sha"); err == nil {
		t.Fatal("expected invalid oid rejection")
	}
}

func TestValidateBranchRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", "../main", "refs/heads//main", "bad@{1}", "-flag", "branch/", "branch.lock"} {
		if err := ValidateBranch(bad); err == nil {
			t.Fatalf("expected %q to fail branch validation", bad)
		}
	}
}

func gitWithStdin(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestMaterializeRejectsCaseFoldingAliasAndWindowsReservedDeviceName(t *testing.T) {
	repo := newRepo(t)
	headOID := git(t, repo, "rev-parse", "HEAD")

	// Build a native Git commit containing distinct `Note.txt` and `note.txt` blobs using
	// `git hash-object` + `git mktree` + `git commit-tree` (works cleanly on all OSes!).
	blob1 := gitWithStdin(t, repo, "first-blob\n", "hash-object", "-w", "--stdin")
	blob2 := gitWithStdin(t, repo, "second-blob\n", "hash-object", "-w", "--stdin")
	treeAlias := gitWithStdin(t, repo,
		"100644 blob "+blob1+"\tNote.txt\n100644 blob "+blob2+"\tnote.txt\n",
		"mktree")
	commitAlias := gitWithStdin(t, repo, "case alias commit\n", "commit-tree", treeAlias, "-p", headOID)

	if isWindows() {
		if checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-alias", commitAlias); err == nil {
			_ = checkout.Cleanup(context.Background())
			t.Fatal("expected Materialize to reject Note.txt + note.txt case-folding collision on Windows")
		}
	}

	// Build a native Git commit containing Windows reserved device filename `NUL.txt`!
	treeNul := gitWithStdin(t, repo,
		"100644 blob "+blob1+"\tNUL.txt\n",
		"mktree")
	commitNul := gitWithStdin(t, repo, "reserved nul commit\n", "commit-tree", treeNul, "-p", headOID)
	if checkout, err := Materialize(context.Background(), ExecRunner{}, repo, "run-nul", commitNul); err == nil {
		_ = checkout.Cleanup(context.Background())
		t.Fatal("expected Materialize to reject Windows reserved path NUL.txt")
	}

	// Direct unit coverage for reserved names & trailing dot/space segments across all OSes.
	for _, bad := range []string{"CON", "prn.log", "dir/AUX.txt", "NUL", "COM1.dat", "LPT9", "dir/file.", "dir/file "} {
		if _, err := validateSnapshotRelativePath(bad); err == nil {
			t.Fatalf("expected validateSnapshotRelativePath(%q) to fail", bad)
		}
	}
}
