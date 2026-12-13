package agentswitch

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func initTestRepo(t *testing.T) string {
	return initTestRepoWithFormat(t, "sha1")
}

func initTestRepoWithFormat(t *testing.T, objectFormat string) string {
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
	run("init", "--object-format="+objectFormat)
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
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, dir)
	if err != nil {
		t.Fatalf("shadow: %v", err)
	}
	defer cleanupShadow()
	blob, err := runShadowGit(ctx, shadow, "", nil, "show", candidate.CandidateOID+":tracked.txt")
	if err != nil {
		t.Fatalf("show candidate blob: %v", err)
	}
	if blob != "dirty-before-stage\n" {
		t.Fatalf("candidate blob mutated after staging: got %q", blob)
	}

	// New P1: Verify candidate_oid is an ORPHAN commit (0 parents) so ancestor history is never exported.
	parents, err := runShadowGit(ctx, shadow, "", nil, "rev-list", "--parents", "-n", "1", candidate.CandidateOID)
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

	// R3 New P1: Extra destination files not in the consented orphan tree MUST be removed
	// and readback manifest MUST match the exact on-disk resulting tree!
	extraPath := filepath.Join(destDir, "stale-extra.txt")
	if err := os.WriteFile(extraPath, []byte("extra\n"), 0o600); err != nil {
		t.Fatalf("write extra: %v", err)
	}
	if _, err := ImportCandidateBundle(ctx, destDir, bundlePath, candidate.CandidateOID, candidate.ManifestSHA256); err != nil {
		t.Fatalf("re-import removing extra file: %v", err)
	}
	if _, err := os.Stat(extraPath); !os.IsNotExist(err) {
		t.Fatalf("expected extra destination file to be removed, stat err=%v", err)
	}
}

// R2 Git snapshot P1 & New P1:
//   - Verify StageRelayCandidate uses Goal 0012 shadow-repo isolation (ignores worktree `.gitattributes`
//     and uses the enrolled egress boundary so custom registered credentials are excluded).
//   - Verify ImportCandidateBundle refuses to follow a destination symlink and leaves zero partial writes!
func TestSnapshotRelayShadowIsolationEnrolledScrubberAndNoFollowImport(t *testing.T) {
	dir := initTestRepo(t)
	ctx := context.Background()

	// Write a worktree .gitattributes trying to invoke a filter + a custom registered secret.
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* filter=evil\n"), 0o600); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("clean-v2\n"), 0o600); err != nil {
		t.Fatalf("write tracked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "team-secret.txt"), []byte("custom_team_secret_9876543210\n"), 0o600); err != nil {
		t.Fatalf("write team secret: %v", err)
	}

	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register([]string{"custom_team_secret_9876543210"}); err != nil {
		t.Fatalf("register secret: %v", err)
	}

	candidate, err := StageRelayCandidate(ctx, dir, RelayStageOptions{Boundary: boundary})
	if err != nil {
		t.Fatalf("stage with enrolled boundary: %v", err)
	}
	for _, e := range candidate.Entries {
		if e.Path == "team-secret.txt" {
			t.Fatalf("registered team secret leaked into candidate entries")
		}
	}

	bundlePath := filepath.Join(t.TempDir(), "relay.bundle")
	if err := ExportCandidateBundle(ctx, dir, candidate, bundlePath); err != nil {
		t.Fatalf("export: %v", err)
	}

	// Place a symlink at destination `tracked.txt` pointing outside the checkout.
	destDir := initTestRepo(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("untouched-outside\n"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	_ = os.Remove(filepath.Join(destDir, "tracked.txt"))
	if err := os.Symlink(outside, filepath.Join(destDir, "tracked.txt")); err != nil {
		t.Skipf("symlinks unavailable on host without privilege: %v", err)
	}
	if _, err := ImportCandidateBundle(ctx, destDir, bundlePath, candidate.CandidateOID, candidate.ManifestSHA256); err == nil {
		t.Fatal("expected ImportCandidateBundle to refuse following destination symlink")
	}
	gotOutside, _ := os.ReadFile(outside)
	if string(gotOutside) != "untouched-outside\n" {
		t.Fatalf("symlink escape modified outside file: %q", string(gotOutside))
	}

	// R3 New P1: Hard link inside destination checkout pointing to an outside file MUST NOT
	// be mutated in-place (atomic new-inode replacement via O_EXCL + rename breaks hard link)!
	hardDest := initTestRepo(t)
	outsideHard := filepath.Join(t.TempDir(), "outside-hardlink.txt")
	if err := os.WriteFile(outsideHard, []byte("untouched-hardlink\n"), 0o600); err != nil {
		t.Fatalf("write outside hardlink: %v", err)
	}
	_ = os.Remove(filepath.Join(hardDest, "tracked.txt"))
	if err := os.Link(outsideHard, filepath.Join(hardDest, "tracked.txt")); err == nil {
		if _, err := ImportCandidateBundle(ctx, hardDest, bundlePath, candidate.CandidateOID, candidate.ManifestSHA256); err != nil {
			t.Fatalf("import over hardlink: %v", err)
		}
		gotHard, _ := os.ReadFile(outsideHard)
		if string(gotHard) != "untouched-hardlink\n" {
			t.Fatalf("hardlink outside checkout was mutated in-place: %q", string(gotHard))
		}
		gotDest, _ := os.ReadFile(filepath.Join(hardDest, "tracked.txt"))
		if string(gotDest) != "clean-v2\n" {
			t.Fatalf("destination tracked.txt after hardlink replacement = %q, want clean-v2", string(gotDest))
		}
	}
}

// P1-11: Editing an already-dirty tracked file keeps the same porcelain status & HEAD
// but MUST change ContentSHA256!
func TestGitStatusContentDigestDetectsEditToAlreadyDirtyFile(t *testing.T) {
	dir := initTestRepo(t)
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty-edit-1\n"), 0o600); err != nil {
		t.Fatalf("write edit 1: %v", err)
	}
	before, err := GitStatus(ctx, dir)
	if err != nil {
		t.Fatalf("before GitStatus: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty-edit-2-different-bytes\n"), 0o600); err != nil {
		t.Fatalf("write edit 2: %v", err)
	}
	after, err := GitStatus(ctx, dir)
	if err != nil {
		t.Fatalf("after GitStatus: %v", err)
	}

	if before.HEAD != after.HEAD || before.StatusSHA256 != after.StatusSHA256 {
		t.Fatalf("expected identical HEAD and porcelain status for dirty->dirty edit")
	}
	if before.ContentSHA256 == after.ContentSHA256 {
		t.Fatalf("ContentSHA256 did not detect edit to already-dirty file: %s", before.ContentSHA256)
	}
}

// P1-09: Interrupted in-progress switch (`staging` with active switch lock + marker
// written before SQLite commit) MUST allow the SAME switch_id to re-enter its own
// fence on restart and preserve exact fidelity losses, while STILL rejecting a foreign switch_id!
func TestSwitchInterruptedInProgressReentersOwnFenceAndPreservesLosses(t *testing.T) {
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	worktree := initTestRepo(t)
	identity, err := worktreeid.Resolve(context.Background(), worktree)
	if err != nil {
		t.Fatalf("resolve worktree: %v", err)
	}
	stagingRoot := filepath.Join(t.TempDir(), "staging")
	stagingDir := filepath.Join(stagingRoot, testSwitchID)
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}

	// Simulate crash AFTER local lock CAS + stop proof + staging + WriteMarker, BEFORE SQLite `installed` commit!
	claimed, err := store.ClaimLocalWorktreeLock(context.Background(), identity.WorktreeID, testRunID, "sess-a", testSwitchID)
	if err != nil || !claimed {
		t.Fatalf("seed lock: claimed=%v err=%v", claimed, err)
	}
	if err := store.RecordWorktreeRelease(context.Background(), state.WorktreeRelease{
		WorktreeID:     identity.WorktreeID,
		OwnerRunID:     testRunID,
		OwnerSessionID: "sess-a",
		LaunchID:       "launch-crash-1",
		ReceiptID:      "rcpt-crash-1",
		ClaimID:        "claim-1",
		Generation:     2,
		RuntimeEpoch:   1,
		OSMechanism:    "windows_job_object",
		Pid:            42,
	}); err != nil {
		t.Fatalf("seed independent durable worktree release: %v", err)
	}
	epochOne := int64(1)
	proofBytes, _ := json.Marshal(StopProof{
		WaitStopped:    true,
		OSMechanism:    "windows_job_object",
		LaunchID:       "launch-crash-1",
		ReceiptID:      "rcpt-crash-1",
		OwnerSessionID: "sess-a",
		ClaimID:        "claim-1",
		Generation:     2,
		RuntimeEpoch:   &epochOne,
	})
	if err := store.RecordSwitchSeedAttempt(context.Background(), state.SwitchSeedAttempt{
		SwitchID:          testSwitchID,
		StagingDir:        stagingDir,
		TargetKind:        "codex",
		StopProofJSON:     string(proofBytes),
		LocalWorktreeID:   identity.WorktreeID,
		ControlWorktreeID: testWorktreeID,
		FromRunID:         testRunID,
		ClaimID:           "claim-1",
		Generation:        2,
		RuntimeEpoch:      1,
		State:             "staging",
	}); err != nil {
		t.Fatalf("seed attempt: %v", err)
	}
	expectedLosses := Losses{EncryptedThinkingStripped: 4, RoleFlattened: 2, TruncatedToolOutput: 1}
	if _, err := WriteMarker(stagingDir, Marker{
		SwitchID:            testSwitchID,
		SeededTargetSession: "seeded-crash-recovered",
		Losses:              expectedLosses,
	}); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	// Foreign switch_id MUST still be excluded!
	foreignReq := Request{
		SwitchID:        "0193ad20-0000-7000-8000-000000000099",
		WorktreeID:      testWorktreeID,
		LocalWorktreeID: identity.WorktreeID,
		WorktreePath:    worktree,
		StagingRoot:     stagingRoot,
		TargetKind:      "codex",
		FromRunID:       testRunID,
	}
	if _, err := Execute(context.Background(), Deps{Store: store, StagingRoot: stagingRoot}, foreignReq); err != ErrWorktreeBusy {
		t.Fatalf("expected ErrWorktreeBusy for foreign switch, got %v", err)
	}

	// Same switch_id MUST re-enter its own fence, reconcile marker + losses, and release lock!
	sameReq := Request{
		SwitchID:        testSwitchID,
		WorktreeID:      testWorktreeID,
		LocalWorktreeID: identity.WorktreeID,
		WorktreePath:    worktree,
		StagingRoot:     stagingRoot,
		TargetKind:      "codex",
		FromRunID:       testRunID,
		FromSession:     "sess-a",
		LaunchID:        "launch-crash-1",
		ClaimID:         "claim-1",
		Generation:      2,
		RuntimeEpoch:    1,
	}
	res, err := Execute(context.Background(), Deps{Store: store, StagingRoot: stagingRoot}, sameReq)
	if err != nil {
		t.Fatalf("recover same switch_id: %v", err)
	}
	if res.Fidelity.SeededTargetSession != "seeded-crash-recovered" || res.Fidelity.Losses != expectedLosses {
		t.Fatalf("unexpected recovered fidelity: %+v", res.Fidelity)
	}
	lock, err := store.LocalWorktreeLock(context.Background(), identity.WorktreeID)
	if err != nil || lock != nil {
		t.Fatalf("expected lock released after recovery, got %+v err=%v", lock, err)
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
			epochZero := int64(0)
			if err := store.RecordWorktreeRelease(context.Background(), state.WorktreeRelease{
				WorktreeID:     testWorktreeID,
				OwnerRunID:     testRunID,
				OwnerSessionID: "sess-a",
				LaunchID:       "launch-restart-1",
				ReceiptID:      "rcpt-restart-1",
				ClaimID:        "claim-restart-1",
				Generation:     1,
				RuntimeEpoch:   0,
				OSMechanism:    "windows_job_object",
				Pid:            99,
			}); err != nil {
				return StopProof{}, err
			}
			return StopProof{
				WaitStopped:    true,
				OSMechanism:    "windows_job_object",
				LaunchID:       "launch-restart-1",
				ReceiptID:      "rcpt-restart-1",
				OwnerSessionID: "sess-a",
				ClaimID:        "claim-restart-1",
				Generation:     1,
				RuntimeEpoch:   &epochZero,
			}, nil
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
		LaunchID:     "launch-restart-1",
		ClaimID:      "claim-restart-1",
		Generation:   1,
		RuntimeEpoch: 0,
		Source:       Source{Provider: "claude_code", ID: "sess-a"},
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
	enrolledBoundary := egress.New(scrubber.NewRegistry())
	if err := enrolledBoundary.Register([]string{"custom_enrolled_secret_xyz987654321"}); err != nil {
		t.Fatalf("register secret: %v", err)
	}

	res, err := Execute(context.Background(), Deps{
		Store: store,
		Stop: func(context.Context) (StopProof, error) {
			return StopProof{WaitStopped: true, OSMechanism: "windows_job_object"}, nil
		},
		Converter:   conv,
		GitStatus:   GitStatus,
		Boundary:    enrolledBoundary,
		StagingRoot: filepath.Join(t.TempDir(), "staging"),
	}, Request{
		SwitchID:     testSwitchID,
		WorktreeID:   testWorktreeID,
		WorktreePath: worktree,
		TargetKind:   "codex",
		FromRunID:    testRunID,
		Source:       Source{Provider: "claude_code", ID: "empty-sess"},
		Context: ContextInputs{
			Attribution: "agent",
			Contract:    "secret=ghp_123456789012345678901234567890123456 custom=custom_enrolled_secret_xyz987654321",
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
	if strings.Contains(string(seedBytes), "ghp_123456789012345678901234567890123456") ||
		strings.Contains(string(seedBytes), "custom_enrolled_secret_xyz987654321") {
		t.Fatalf("raw or enrolled secret leaked into fallback seed:\n%s", string(seedBytes))
	}
	if !strings.Contains(string(seedBytes), "HEAD:") {
		t.Fatalf("post-stop git status missing from fallback seed:\n%s", string(seedBytes))
	}

	// P1-09: Concurrent same-ID switch re-entry MUST be excluded by OS lock while live!
	started := make(chan struct{})
	release := make(chan struct{})
	liveSwitchID := "0193ad20-0000-7000-8000-000000000077"
	liveDeps := Deps{
		Store: store,
		Stop: func(context.Context) (StopProof, error) {
			close(started)
			<-release
			return StopProof{WaitStopped: true, OSMechanism: "windows_job_object"}, nil
		},
		Converter:   conv,
		GitStatus:   GitStatus,
		StagingRoot: filepath.Join(t.TempDir(), "staging-live"),
	}
	liveReq := Request{
		SwitchID:     liveSwitchID,
		WorktreeID:   testWorktreeID,
		WorktreePath: worktree,
		TargetKind:   "codex",
		FromRunID:    testRunID,
		Source:       Source{Provider: "claude_code", ID: "empty-sess"},
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := Execute(context.Background(), liveDeps, liveReq)
		firstDone <- err
	}()
	<-started
	if _, err := Execute(context.Background(), liveDeps, liveReq); err != ErrWorktreeBusy {
		close(release)
		<-firstDone
		t.Fatalf("expected ErrWorktreeBusy for concurrent same-ID switch, got %v", err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first live switch err: %v", err)
	}
}

func TestImportCandidateBundleRecoverablePreservesBackupWhenRollbackMarkerWriteFails(t *testing.T) {
	ctx := context.Background()
	srcDir := initTestRepo(t)
	destDir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(srcDir, "tracked.txt"), []byte("updated-v2\n"), 0o600); err != nil {
		t.Fatalf("write src tracked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub.txt"), []byte("sub-v2\n"), 0o600); err != nil {
		t.Fatalf("write src sub: %v", err)
	}
	cand, err := StageRelayCandidate(ctx, srcDir, RelayStageOptions{})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	bundlePath := filepath.Join(t.TempDir(), "relay.bundle")
	if err := ExportCandidateBundle(ctx, srcDir, cand, bundlePath); err != nil {
		t.Fatalf("export: %v", err)
	}
	// Place an extra directory at destDir/sub.txt to trigger failWithRollback after tracked.txt is written,
	// or tamper via directory collision? Note rejectDestinationSymlinks runs before backup; instead
	// make a non-writable file? Better: simulate journal write failure when RollbackCompleted=true
	// by creating a destination file whose extra removal fails or by making a readback mismatch!
	// Trigger failWithRollback during readback: fail RollbackCompleted write while using a tampered
	// file written into destDir? Actually easiest deterministic path: place an extra non-regular
	// file isn't allowed before mutation, so test failWithRollback by injecting a hook that
	// corrupts destDir during initial journal write so readbackManifest != expectedManifestSHA!
	journalStore, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer journalStore.Close()
	backupRoot := filepath.Join(t.TempDir(), "recovery")
	restore := SetSaveRelayRecoveryJournalHookForTest(func(_ string, j RelayRecoveryJournal) error {
		if !j.RollbackCompleted {
			// Drop an unexpected extra file right before promotion completes so readback fails
			// and invokes failWithRollback!
			_ = os.WriteFile(filepath.Join(destDir, "concurrent-extra.txt"), []byte("boom\n"), 0o600)
			return nil
		}
		return os.ErrPermission
	})
	defer restore()

	_, _, _, err = ImportCandidateBundleRecoverable(ctx, destDir, bundlePath, cand.CandidateOID, cand.ManifestSHA256, "t1", journalStore, backupRoot)
	if err == nil || !strings.Contains(err.Error(), "persist rollback_completed marker failed") {
		t.Fatalf("expected rollback_completed marker write failure, got %v", err)
	}
	jLoaded, loadErr := LoadRelayRecoveryJournal(ctx, journalStore, "t1")
	if loadErr != nil || jLoaded == nil {
		t.Fatalf("expected journal retained, got (%+v, %v)", jLoaded, loadErr)
	}
	if jLoaded.RollbackCompleted {
		t.Fatal("expected RollbackCompleted=false when marker write failed")
	}
	if _, statErr := os.Stat(jLoaded.BackupDir); statErr != nil {
		t.Fatalf("expected BackupDir %q preserved when marker write failed: %v", jLoaded.BackupDir, statErr)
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

func TestImportCandidateBundleRecoverableVerifiesSHA256ReadbackManifest(t *testing.T) {
	ctx := context.Background()
	srcDir := initTestRepoWithFormat(t, "sha256")
	destDir := initTestRepoWithFormat(t, "sha256")
	if err := os.WriteFile(filepath.Join(srcDir, "tracked.txt"), []byte("sha256-v2\n"), 0o600); err != nil {
		t.Fatalf("write src tracked: %v", err)
	}
	cand, err := StageRelayCandidate(ctx, srcDir, RelayStageOptions{})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(cand.CandidateOID) != 64 {
		t.Fatalf("expected a SHA-256 candidate oid, got %q", cand.CandidateOID)
	}
	bundlePath := filepath.Join(t.TempDir(), "relay.bundle")
	if err := ExportCandidateBundle(ctx, srcDir, cand, bundlePath); err != nil {
		t.Fatalf("export: %v", err)
	}
	journalStore, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	defer journalStore.Close()

	imported, _, cleanup, err := ImportCandidateBundleRecoverable(
		ctx, destDir, bundlePath, cand.CandidateOID, cand.ManifestSHA256, "sha256-transfer",
		journalStore, filepath.Join(t.TempDir(), "recovery"),
	)
	if err != nil {
		t.Fatalf("import into SHA-256 repository: %v", err)
	}
	cleanup()
	if imported.ManifestSHA256 != cand.ManifestSHA256 {
		t.Fatalf("imported manifest %q != staged manifest %q", imported.ManifestSHA256, cand.ManifestSHA256)
	}
	if raw, rErr := os.ReadFile(filepath.Join(destDir, "tracked.txt")); rErr != nil || string(raw) != "sha256-v2\n" {
		t.Fatalf("expected promoted tracked.txt, got %q err=%v", string(raw), rErr)
	}
}

func TestSnapshotRelayEmptyCandidateMarshalsNonNullEntries(t *testing.T) {
	dir := initTestRepo(t)
	ctx := context.Background()

	// Exclude every file so the staged candidate legitimately contains zero files.
	cand, err := StageRelayCandidate(ctx, dir, RelayStageOptions{ExcludeGlobs: []string{"*"}})
	if err != nil {
		t.Fatalf("stage empty candidate: %v", err)
	}
	if cand.Entries == nil || len(cand.Entries) != 0 {
		t.Fatalf("expected non-nil empty Entries slice, got %#v", cand.Entries)
	}
	if cand.TotalBytes != 0 {
		t.Fatalf("expected TotalBytes == 0, got %d", cand.TotalBytes)
	}
	rawCand, err := json.Marshal(cand)
	if err != nil {
		t.Fatalf("marshal RelayCandidate: %v", err)
	}
	if !strings.Contains(string(rawCand), `"entries":[]`) {
		t.Fatalf("expected RelayCandidate JSON to contain \"entries\":[], got %s", string(rawCand))
	}
	// Also verify the exact daemon->Control manifest map shape from workroom_handoff.go.
	rawManifest, err := json.Marshal(map[string]any{"entries": cand.Entries, "total_bytes": cand.TotalBytes})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if string(rawManifest) != `{"entries":[],"total_bytes":0}` {
		t.Fatalf("expected exact empty manifest JSON, got %s", string(rawManifest))
	}
}
