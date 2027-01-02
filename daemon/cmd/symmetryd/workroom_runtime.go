package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// startWorkroomLiveRelay connects before child launch so commands can reach the live
// consumer and quarantine updates can invalidate queued commands and local artifacts.
// Diff projection is submitted separately over HTTP, not by the relay.
func startWorkroomLiveRelay(
	parentCtx context.Context,
	rt *daemonRuntime,
	workroomID string,
	sink *workroomTimelineSink,
) (*workroom.Client, *workroom.Relay, func(), error) {
	relayCtx, cancel := context.WithCancel(parentCtx)
	relay := workroom.NewRelay(workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(parentCtx, workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}
	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}
	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, workroomID, relay, dial)
	client.RunFence = func(runID string) (string, bool) {
		if c, ok := sink.RunFence(runID); ok {
			return c, true
		}
		return rt.store.CommandReceiptFence(parentCtx, runID)
	}
	relay.SetRunFenceLookup(client.RunFence)
	relay.SetCommandAcknowledger(client.AckCommand)
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)
	relay.SetSteerSettler(controlSteerSettler(rt, sink))
	relay.SetCommandOwnershipChecker(sink.OwnsLiveRun)
	relay.SetCommandResultHandler(func(cmdCtx context.Context, cmd workroom.Command) (string, error) {
		return sink.DeliverCommand(cmdCtx, cmd)
	})
	relay.SetQuarantineHook(func(seq int64, redactedID string) {
		client.PurgeQuarantinedCommands(seq, redactedID)
		if err := sink.EvictQuarantinedArtifacts(seq, redactedID); err != nil {
			sink.mu.Lock()
			sink.evictionErr = errors.Join(sink.evictionErr, err)
			sink.mu.Unlock()
		}
	})
	// P1-06: Before executing any dequeued buffered command, re-verify against the
	// current Control repeatable-read state + durable tombstones (never executing a pre-redaction command!).
	relay.SetCommandVerifier(func(vCtx context.Context, cmd workroom.Command) error {
		if _, pullErr := client.PullEventsNow(vCtx); pullErr != nil {
			return fmt.Errorf("synchronize authoritative workroom state before command %s: %w", cmd.ID, pullErr)
		}
		if cmd.CoveredSeq != nil && *cmd.CoveredSeq > 0 {
			if q, qErr := rt.store.IsSequenceOrEventQuarantined(vCtx, workroomID, *cmd.CoveredSeq, ""); qErr != nil {
				return qErr
			} else if q {
				return fmt.Errorf("command %s references quarantined seq %d", cmd.ID, *cmd.CoveredSeq)
			}
		}
		if ids, idErr := rt.store.ListQuarantinedEventIDs(vCtx, workroomID); idErr != nil {
			return idErr
		} else if id := workroom.MatchingQuarantinedEventID(cmd.Payload, ids...); id != "" {
			return fmt.Errorf("command %s references quarantined event %q", cmd.ID, id)
		}
		return nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(relayCtx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	joinCtx, cancelJoin := context.WithTimeout(parentCtx, 5*time.Second)
	joinErr := client.WaitInitialJoin(joinCtx)
	cancelJoin()
	if joinErr != nil {
		stop()
		return nil, nil, func() {}, fmt.Errorf("initial workroom join/redaction synchronization failed: %w", joinErr)
	}
	return client, relay, stop, nil
}

// controlSteerSettler settles steer outcomes exclusively through Control's idempotent
// HTTP steer endpoints using the live run token when available and the enrolled instance
// token for post-restart/reconnect replay.
func controlSteerSettler(rt *daemonRuntime, sink *workroomTimelineSink) workroom.SteerSettleFunc {
	return func(ctx context.Context, outcome string, settlement workroom.SteerSettlement) error {
		if rt == nil || rt.client == nil {
			return errors.New("steer settlement requires a control client")
		}
		token := rt.token
		if sink != nil {
			if runToken, ok := sink.RunToken(settlement.RunID); ok {
				token = runToken
			}
		}
		switch outcome {
		case workroom.SteerOutcomeApplied:
			_, err := rt.client.AckSteerApplied(ctx, token, settlement.RunID, settlement.CommandID, control.SteerAppliedRequest{
				TurnID:         settlement.TurnID,
				CoveredRoomSeq: settlement.CoveredRoomSeq,

				ClaimID: settlement.ClaimID,
			})
			return err
		case workroom.SteerOutcomeNotApplied, workroom.SteerOutcomeUnknown:
			_, err := rt.client.SteerUnapplied(ctx, token, settlement.RunID, settlement.CommandID, control.SteerUnappliedRequest{
				TurnID: settlement.TurnID,
				Status: outcome,

				ClaimID: settlement.ClaimID,
			})
			return err
		default:
			return fmt.Errorf("unsupported steer settlement outcome %q", outcome)
		}
	}
}

// validateStartTurnReceipt enforces the committed turn-start receipt BEFORE any seed
// bytes reach a child process: matching run/turn, the authoritative redaction version,
// and the canonical seed digest.
func validateStartTurnReceipt(receipt *control.StartTurnReceipt, runID, turnID string, expectedRV int64) error {
	if receipt == nil {
		return errors.New("missing start-turn receipt")
	}
	if strings.TrimSpace(receipt.RunID) != runID {
		return fmt.Errorf("start-turn receipt run_id mismatch: got %q want %q", receipt.RunID, runID)
	}
	if strings.TrimSpace(receipt.TurnID) != turnID {
		return fmt.Errorf("start-turn receipt turn_id mismatch: got %q want %q", receipt.TurnID, turnID)
	}
	if receipt.RedactionVersion != expectedRV {
		return fmt.Errorf("start-turn receipt redaction_version %d != expected %d", receipt.RedactionVersion, expectedRV)
	}
	if receipt.CanonicalSeedJSON == "" {
		return errors.New("start-turn receipt missing canonical_seed_json")
	}
	gotSHA := strings.TrimSpace(receipt.SeedSHA256)
	if gotSHA == "" {
		return errors.New("start-turn receipt missing seed_sha256")
	}
	computedSHA := sha256Hex([]byte(receipt.CanonicalSeedJSON))
	if !strings.EqualFold(gotSHA, computedSHA) {
		return fmt.Errorf("start-turn receipt seed_sha256 %q does not match canonical_seed_json digest %q", gotSHA, computedSHA)
	}
	return nil
}

// verifyAdmittedWorktreeIdentity confirms the resolved physical `--path` matches Control's
// admitted worktree identity BEFORE acquiring the local writer lock or starting any child
// process (P1-01).
func verifyAdmittedWorktreeIdentity(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	identity worktreeid.Identity,
) error {
	if admitted.LocalWorktreeID != "" && admitted.LocalWorktreeID != identity.WorktreeID {
		return fmt.Errorf("resolved physical worktree %q != Control admitted local_worktree_id %q", identity.WorktreeID, admitted.LocalWorktreeID)
	}
	if admitted.WorktreeID == "" {
		return nil
	}
	if admitted.LocalWorktreeID != "" {
		return nil
	}
	summary, _, err := summarizeWorktree(ctx, identity.Toplevel)
	if err != nil {
		return fmt.Errorf("summarize worktree for admission verification: %w", err)
	}
	regBody, err := json.Marshal(registrationBody{
		SchemaVersion:    "symmetry.v2.worktree_registration",
		InstanceID:       rt.instanceID(),
		WorktreeID:       identity.WorktreeID,
		GitDirFSID:       identity.GitDirFSID,
		ToplevelFSID:     identity.ToplevelFSID,
		GitCommonDirFSID: identity.CommonDirFSID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		DisplayPath:      identity.Toplevel,
		ReadOnly:         &summary,
	})
	if err != nil {
		return err
	}
	scrubbed, err := rt.scrubStructured(regBody)
	if err != nil {
		return err
	}
	ack, err := rt.client.RegisterWorktree(ctx, rt.token, rt.instanceID(), identity.WorktreeID, scrubbed)
	if err != nil {
		return fmt.Errorf("verify physical worktree against admitted worktree %s: %w", admitted.WorktreeID, err)
	}
	if ack.WorktreeID != "" && ack.WorktreeID != admitted.WorktreeID {
		return fmt.Errorf("physical worktree %q maps to Control %q != admitted %q", identity.WorktreeID, ack.WorktreeID, admitted.WorktreeID)
	}
	if ack.LocalWorktreeID != "" && ack.LocalWorktreeID != identity.WorktreeID {
		return fmt.Errorf("Control local_worktree_id %q != physical %q", ack.LocalWorktreeID, identity.WorktreeID)
	}
	return nil
}

// verifySeedFileDigest reads back the exact materialized `seed.json` from disk and
// verifies its SHA-256 equals Control's authoritative `expectedSHA` (P1-03).
func verifySeedFileDigest(seedPath, expectedSHA string) (string, error) {
	raw, err := os.ReadFile(seedPath)
	if err != nil {
		return "", fmt.Errorf("read materialized seed %q: %w", seedPath, err)
	}
	actualSHA := sha256Hex(raw)
	if expectedSHA != "" && actualSHA != expectedSHA {
		return "", fmt.Errorf("materialized seed digest %q != Control authoritative seed_sha256 %q", actualSHA, expectedSHA)
	}
	return actualSHA, nil
}

// buildScrubbedChildEnv scrubs inherited environment variables that leak or point at the
// live writer checkout path when running a readonly/reconciliation turn (P1-04).
func buildScrubbedChildEnv(accessMode, liveWorktreeDir, execDir string, extra []string) []string {
	env, err := supervise.BuildEnv(os.Environ(), supervise.EnvPolicy{
		AccessMode:      accessMode,
		LiveWorktreeDir: liveWorktreeDir,
		ExecDir:         execDir,
		Extra:           extra,
	})
	if err != nil {
		return nil
	}
	return env
}

// materializeReadOnlySnapshotFromShadow snapshots the checkout into a clean isolated
// read-only temp directory from an IMMUTABLE Git tree/index export via Goal 0012's isolated
// shadow (`NewIsolatedGitShadow` + `ls-tree`/`cat-file`), NEVER copying the live mutable
// working tree and ALWAYS failing closed on any shadow/snapshot error (P1-04).
func materializeReadOnlySnapshotFromShadow(ctx context.Context, srcDir string) (string, string, func(), error) {
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, srcDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("create isolated shadow for readonly snapshot: %w", err)
	}
	defer cleanupShadow()

	roDir, cleanup, err := exportImmutableGitTreeReadOnly(ctx, shadow)
	if err != nil {
		return "", "", nil, err
	}
	digest, err := hashTreeReadOnly(roDir)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	return roDir, digest, cleanup, nil
}

// exportImmutableGitTreeReadOnly materializes the committed HEAD tree directly from
// immutable Git object blobs inside the isolated shadow, completely decoupled from
// concurrent live writer edits on `shadow.WorkTree` (P1-04).
func exportImmutableGitTreeReadOnly(ctx context.Context, shadow worktreeid.IsolatedShadow) (string, func(), error) {
	roDir, err := os.MkdirTemp("", "symmetry-readonly-*")
	if err != nil {
		return "", nil, err
	}
	var createdDirs []string
	cleanup := func() {
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Chmod(createdDirs[i], 0o700)
		}
		_ = filepath.WalkDir(roDir, func(p string, d os.DirEntry, err error) error {
			if err == nil {
				if d.IsDir() {
					_ = os.Chmod(p, 0o700)
				} else {
					_ = os.Chmod(p, 0o600)
				}
			}
			return nil
		})
		_ = os.RemoveAll(roDir)
	}

	lsOut, err := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("list immutable HEAD tree for readonly snapshot: %w", err)
	}

	dirSeen := map[string]struct{}{}
	for _, rec := range bytes.Split(lsOut, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		metaBytes, pathBytes, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(metaBytes))
		if len(fields) < 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			continue
		}
		rel := string(pathBytes)
		if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") || strings.Contains(rel, "\\") {
			continue
		}
		blob, bErr := worktreeid.RunIsolatedShadowGit(ctx, shadow, "", nil, "cat-file", "blob", fields[2])
		if bErr != nil {
			cleanup()
			return "", nil, fmt.Errorf("export immutable blob %q: %w", rel, bErr)
		}
		dst := filepath.Join(roDir, filepath.FromSlash(rel))
		parent := filepath.Dir(dst)
		if parent != roDir {
			if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
				cleanup()
				return "", nil, mkErr
			}
			for p := parent; p != roDir && p != "." && p != string(filepath.Separator); p = filepath.Dir(p) {
				if _, seen := dirSeen[p]; !seen {
					dirSeen[p] = struct{}{}
					createdDirs = append(createdDirs, p)
				}
			}
		}
		if wErr := os.WriteFile(dst, blob, 0o400); wErr != nil {
			cleanup()
			return "", nil, wErr
		}
	}

	for i := len(createdDirs) - 1; i >= 0; i-- {
		_ = os.Chmod(createdDirs[i], 0o500)
	}
	_ = os.Chmod(roDir, 0o500)
	return roDir, cleanup, nil
}

func hashTreeReadOnly(rootDir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(rootDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		_, _ = h.Write([]byte(filepath.ToSlash(rel)))
		_, _ = h.Write([]byte{0})
		if d.IsDir() {
			_, _ = h.Write([]byte("D\n"))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, _ = h.Write([]byte(sha256Hex(data) + "\n"))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func runWorkroomDiff(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom diff", flag.ContinueOnError)
	taskID := flags.String("task", "", "task UUID")
	runID := flags.String("run", "", "owning writer run UUID (required)")
	worktreeID := flags.String("worktree", "", "Control worktree UUID (required)")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*taskID) == "" || strings.TrimSpace(*runID) == "" || strings.TrimSpace(*worktreeID) == "" {
		return errors.New("workroom diff requires --task, --run, and --worktree")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	identity, err := worktreeid.Resolve(ctx, *worktreePath)
	if err != nil {
		return err
	}
	snap, err := rt.execution().PublishDiff(ctx, *taskID, *runID, *worktreeID, identity)
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"task_id":       *taskID,
		"run_id":        *runID,
		"worktree_id":   *worktreeID,
		"head":          snap.HEAD,
		"branch":        snap.Branch,
		"dirty":         snap.Dirty > 0,
		"changed_paths": snap.Dirty,
	})
}

func seedPayloadRedactionVersion(payload map[string]any) (int64, bool) {
	if payload == nil {
		return 0, false
	}
	raw, ok := payload["redaction_version"]
	if !ok {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
