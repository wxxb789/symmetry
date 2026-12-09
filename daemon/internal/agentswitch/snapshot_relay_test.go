package agentswitch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}
	run("add", "tracked.txt")
	run("commit", "-m", "initial")
	return dir
}

func TestSnapshotRelayStagesImmutableCandidateAndIgnoresLaterWorktreeEdits(t *testing.T) {
	dir := initTestRepo(t)
	ctx := context.Background()

	// Modify tracked file and add a secret-bearing file + clean untracked file.
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty-before-stage\n"), 0o600); err != nil {
		t.Fatalf("write dirty: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("clean notes\n"), 0o600); err != nil {
		t.Fatalf("write notes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "leaked.txt"), []byte("token=ghp_123456789012345678901234567890123456\n"), 0o600); err != nil {
		t.Fatalf("write leaked: %v", err)
	}

	candidate, err := StageRelayCandidate(ctx, dir, RelayStageOptions{})
	if err != nil {
		t.Fatalf("stage relay candidate: %v", err)
	}
	if candidate.CandidateOID == "" || candidate.ManifestSHA256 == "" {
		t.Fatalf("incomplete candidate: %+v", candidate)
	}

	// Secret-bearing blob must be excluded from the scanned immutable candidate.
	foundExcluded := false
	for _, p := range candidate.ExcludedPaths {
		if p == "leaked.txt" {
			foundExcluded = true
		}
	}
	if !foundExcluded {
		t.Fatalf("expected leaked.txt in excluded paths, got %v", candidate.ExcludedPaths)
	}
	for _, entry := range candidate.Entries {
		if entry.Path == "leaked.txt" {
			t.Fatalf("secret file leaked into candidate entries: %+v", candidate.Entries)
		}
	}

	// Mutate the working tree AFTER staging (simulating concurrent IDE edits):
	// the exported bundle and candidate_oid MUST still contain the pre-edit immutable blobs.
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("MUTATED-AFTER-STAGE\n"), 0o600); err != nil {
		t.Fatalf("mutate after stage: %v", err)
	}

	bundlePath := filepath.Join(t.TempDir(), "relay.bundle")
	if err := ExportCandidateBundle(ctx, dir, candidate, bundlePath); err != nil {
		t.Fatalf("export candidate bundle: %v", err)
	}

	// Verify the blob inside candidate_oid still holds "dirty-before-stage\n".
	blob, err := runGitEnv(ctx, dir, isolatedGitEnv(), "show", candidate.CandidateOID+":tracked.txt")
	if err != nil {
		t.Fatalf("show candidate blob: %v", err)
	}
	if blob != "dirty-before-stage\n" {
		t.Fatalf("candidate blob mutated after staging: got %q", blob)
	}

	// New P1: Verify candidate_oid is an ORPHAN commit (0 parents) so ancestor history is never exported.
	parents, err := runGitEnv(ctx, dir, isolatedGitEnv(), "rev-list", "--parents", "-n", "1", candidate.CandidateOID)
	if err != nil {
		t.Fatalf("rev-list parents: %v", err)
	}
	if len(strings.Fields(strings.TrimSpace(parents))) != 1 {
		t.Fatalf("candidate commit must be an orphan commit with 0 parents, got %q", parents)
	}

	// P2-09: Import bundle into a fresh destination worktree and verify exact candidate_oid + manifest digest!
	destDir := initTestRepo(t)
	imported, err := ImportCandidateBundle(ctx, destDir, bundlePath, candidate.CandidateOID, candidate.ManifestSHA256)
	if err != nil {
		t.Fatalf("import candidate bundle into destination: %v", err)
	}
	if imported.CandidateOID != candidate.CandidateOID || imported.ManifestSHA256 != candidate.ManifestSHA256 {
		t.Fatalf("imported mismatch: got %+v want %+v", imported, candidate)
	}
	destTracked, err := os.ReadFile(filepath.Join(destDir, "tracked.txt"))
	if err != nil || string(destTracked) != "dirty-before-stage\n" {
		t.Fatalf("destination tracked.txt = %q err=%v", string(destTracked), err)
	}
	if _, err := os.Stat(filepath.Join(destDir, "leaked.txt")); !os.IsNotExist(err) {
		t.Fatalf("secret file leaked into destination worktree!")
	}

	// Tampered expected manifest digest MUST fail closed on destination import.
	if _, err := ImportCandidateBundle(ctx, destDir, bundlePath, candidate.CandidateOID, strings.Repeat("0", 64)); err == nil {
		t.Fatal("expected mismatch error when expected manifest digest differs")
	}
}

func TestSwitchRestartReconcilesDurableAttemptWithoutReRunningStopOrCCC(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	worktree := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(worktree, "tracked.txt"), []byte("keep-dirty\n"), 0o600); err != nil {
		t.Fatalf("write dirty: %v", err)
	}

	stopCalls := 0
	cccCalls := 0
	conv := &countingConverter{
		available: true,
		conversion: Conversion{
			Converted:           true,
			Installed:           true,
			Loaded:              true,
			SeededTargetSession: "seeded-b-1",
			Losses: Losses{
				EncryptedThinkingStripped: 3,
				RoleFlattened:             2,
				TruncatedToolOutput:       1,
			},
		},
		onCall: func() { cccCalls++ },
	}

	deps := Deps{
		Store: store,
		Stop: func(context.Context) (StopProof, error) {
			stopCalls++
			return StopProof{WaitStopped: true, OSMechanism: "windows_job_object"}, nil
		},
		Converter:   conv,
		GitStatus:   GitStatus,
		StagingRoot: filepath.Join(t.TempDir(), "staging"),
	}
	req := Request{
		SwitchID:     testSwitchID,
		WorktreeID:   testWorktreeID,
		WorktreePath: worktree,
		TargetKind:   "codex",
		FromRunID:    testRunID,
		FromSession:  "sess-a",
		Source:       Source{Provider: "claude", ID: "sess-a"},
	}

	first, err := Execute(context.Background(), deps, req)
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if stopCalls != 1 || cccCalls != 1 || first.Fidelity.SeededTargetSession != "seeded-b-1" {
		t.Fatalf("first: stop=%d ccc=%d fidelity=%+v", stopCalls, cccCalls, first.Fidelity)
	}

	// Simulate real crash/reopen boundary: close SQLite store, reopen a fresh handle,
	// and verify Execute reconciles durable installed attempt with EXACT persisted losses (P1-09, P2-08)!
	storePath := store.Path()
	_ = store.Close()
	reopened, err := state.Open(storePath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	deps.Store = reopened

	restarted, err := Execute(context.Background(), deps, req)
	if err != nil {
		t.Fatalf("restarted execute: %v", err)
	}
	if stopCalls != 1 || cccCalls != 1 {
		t.Fatalf("restart re-executed destructive steps: stop=%d ccc=%d", stopCalls, cccCalls)
	}
	if restarted.Fidelity.SeededTargetSession != "seeded-b-1" || !restarted.Fidelity.Loaded {
		t.Fatalf("restarted fidelity = %+v", restarted.Fidelity)
	}
	if restarted.Fidelity.Losses != conv.conversion.Losses {
		t.Fatalf("restart dropped original fidelity losses: got %+v want %+v", restarted.Fidelity.Losses, conv.conversion.Losses)
	}

	// Dirty file untouched.
	content, err := os.ReadFile(filepath.Join(worktree, "tracked.txt"))
	if err != nil || string(content) != "keep-dirty\n" {
		t.Fatalf("dirty file altered: %q err=%v", string(content), err)
	}
}

func TestNoTransferableConversationFallsBackToScrubbedConstructedContext(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	worktree := initTestRepo(t)
	conv := &countingConverter{
		available: true,
		err:       ErrNoTransferableConversation,
	}

	res, err := Execute(context.Background(), Deps{
		Store: store,
		Stop: func(context.Context) (StopProof, error) {
			return StopProof{WaitStopped: true, OSMechanism: "windows_job_object"}, nil
		},
		Converter:   conv,
		GitStatus:   GitStatus,
		StagingRoot: filepath.Join(t.TempDir(), "staging"),
	}, Request{
		SwitchID:     testSwitchID,
		WorktreeID:   testWorktreeID,
		WorktreePath: worktree,
		TargetKind:   "codex",
		FromRunID:    testRunID,
		Source:       Source{Provider: "claude", ID: "empty-sess"},
		Context: ContextInputs{
			Attribution: "agent",
			Contract:    "secret=ghp_123456789012345678901234567890123456",
			TargetKind:  "codex",
		},
		AbortedTools: 0,
	})
	if err != nil {
		t.Fatalf("expected clean fallback, got err: %v", err)
	}
	if res.Fidelity.Losses.FallbackConstructed != 1 || res.Fidelity.Losses.AbortedPartialTool != 0 {
		t.Fatalf("unexpected fallback losses: %+v", res.Fidelity.Losses)
	}
	seedBytes, err := os.ReadFile(res.SeedPath)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	if strings.Contains(string(seedBytes), "ghp_123456789012345678901234567890123456") {
		t.Fatal("raw secret leaked into fallback seed")
	}
	if !strings.Contains(string(seedBytes), "HEAD:") {
		t.Fatalf("post-stop git status missing from fallback seed:\n%s", string(seedBytes))
	}
}

type countingConverter struct {
	available  bool
	conversion Conversion
	err        error
	onCall     func()
}

func (c *countingConverter) Available(string) bool { return c.available }

func (c *countingConverter) Continue(_ context.Context, _ string, _ Source, _, _ string) (Conversion, error) {
	if c.onCall != nil {
		c.onCall()
	}
	return c.conversion, c.err
}
