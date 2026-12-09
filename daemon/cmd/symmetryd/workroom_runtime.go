package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// startWorkroomLiveRelay creates and connects a real live Workroom relay+sink+client
// bound to the active turn so `abort`, `steer`, `approve_tool`, quarantine evictions,
// and live Diff updates all flow through ONE shared sink/consumer map (P1-01, P1-06, P1-08, P2-09).
func startWorkroomLiveRelay(
	parentCtx context.Context,
	rt *daemonRuntime,
	workroomID string,
	sink *workroomTimelineSink,
) (*workroom.Client, *workroom.Relay, func()) {
	relayCtx, cancel := context.WithCancel(parentCtx)
	relay := workroom.NewRelay(workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(parentCtx, workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}
	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}
	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, workroomID, relay, dial)
	relay.SetTurnOutcomeCommandAcknowledger(client.AckCommandOutcomeForTurn)
	relay.SetCommandResultHandler(func(cmdCtx context.Context, cmd workroom.Command) (string, error) {
		return sink.DeliverCommand(cmdCtx, cmd)
	})
	relay.SetQuarantineHook(func(seq int64, redactedID string) {
		client.PurgeQuarantinedCommands(seq, redactedID)
		sink.EvictQuarantinedArtifacts(seq, redactedID)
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
	return client, relay, stop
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
	// When Control only supplied the Control worktree UUID (no local_worktree_id), verify via
	// RegisterWorktree that THIS exact physical worktree maps to `admitted.WorktreeID`!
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

// waitAndVerifySeedReceipt waits briefly for the launched child/adapter to consume `seed.json`
// and write an exact bound `SYMMETRY_SEED_RECEIPT_FILE` matching `(run_id, turn_id, seed_room_seq,
// seed_sha256)` BEFORE StartTurn advances Control's freshness watermark (P1-03).
func waitAndVerifySeedReceipt(
	ctx context.Context,
	path string,
	runID, turnID string,
	expectedSeq int64,
	expectedSHA string,
	timeout time.Duration,
) (*control.SeedReceipt, error) {
	deadline := time.Now().Add(timeout)
	for {
		receipt, err := readAndVerifySeedReceipt(path, runID, turnID, expectedSeq, expectedSHA)
		if err == nil && receipt != nil {
			return receipt, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func readAndVerifySeedReceipt(path, runID, turnID string, expectedSeq int64, expectedSHA string) (*control.SeedReceipt, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var receipt control.SeedReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("parse seed receipt: %w", err)
	}
	if receipt.RunID != runID || receipt.TurnID != turnID {
		return nil, fmt.Errorf("seed receipt identity (%q, %q) != (%q, %q)", receipt.RunID, receipt.TurnID, runID, turnID)
	}
	if receipt.SeedSHA256 != expectedSHA {
		return nil, fmt.Errorf("seed receipt digest %q != expected %q", receipt.SeedSHA256, expectedSHA)
	}
	if receipt.SeedRoomSeq != expectedSeq {
		return nil, fmt.Errorf("seed receipt room seq %d != admitted %d", receipt.SeedRoomSeq, expectedSeq)
	}
	return &receipt, nil
}

// buildScrubbedChildEnv scrubs inherited environment variables that leak or point at the
// live writer checkout path when running a readonly/reconciliation turn (P1-04).
func buildScrubbedChildEnv(accessMode, liveWorktreeDir, execDir string, extra []string) []string {
	cleanLive := filepath.Clean(liveWorktreeDir)
	lowerLive := strings.ToLower(cleanLive)
	slashLive := strings.ToLower(filepath.ToSlash(cleanLive))
	childEnv := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		v := kv[idx+1:]
		if accessMode == "readonly" {
			upperK := strings.ToUpper(k)
			if upperK == "PWD" || upperK == "OLDPWD" || upperK == "GIT_DIR" || upperK == "GIT_WORK_TREE" || upperK == "GIT_INDEX_FILE" || upperK == "GIT_COMMON_DIR" {
				continue
			}
			lowerV := strings.ToLower(v)
			if cleanLive != "" && (strings.Contains(lowerV, lowerLive) || strings.Contains(strings.ToLower(filepath.ToSlash(v)), slashLive)) {
				continue
			}
		}
		childEnv = append(childEnv, kv)
	}
	if accessMode == "readonly" {
		childEnv = append(childEnv, "PWD="+execDir, "SYMMETRY_READONLY=1")
	}
	return append(childEnv, extra...)
}

// materializeReadOnlySnapshotFromShadow snapshots the checkout into a clean isolated
// read-only temp directory using Goal 0012's isolated Git shadow (`NewIsolatedGitShadow`)
// so the snapshot is decoupled from live checkout writes and contains no live `.git` dir,
// then marks all files/dirs read-only and returns an integrity digest (P1-04).
func materializeReadOnlySnapshotFromShadow(ctx context.Context, srcDir string) (string, string, func(), error) {
	shadow, cleanupShadow, err := worktreeid.NewIsolatedGitShadow(ctx, srcDir)
	if err != nil {
		// Fall back to direct read-only snapshot if srcDir has no Git shadow.
		roDir, cleanup, roErr := materializeReadOnlySnapshot(srcDir)
		if roErr != nil {
			return "", "", nil, roErr
		}
		digest, _ := hashTreeReadOnly(roDir)
		return roDir, digest, cleanup, nil
	}
	defer cleanupShadow()

	roDir, cleanup, err := materializeReadOnlySnapshot(shadow.WorkTree)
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

// materializeReadOnlySnapshot copies the non-.git files of srcDir into an isolated
// temp directory with read-only permissions so a readonly/reconciliation turn can
// NEVER mutate the live writer worktree (P1-04).
func materializeReadOnlySnapshot(srcDir string) (string, func(), error) {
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

	err = filepath.WalkDir(srcDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		dst := filepath.Join(roDir, rel)
		if d.IsDir() {
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return err
			}
			createdDirs = append(createdDirs, dst)
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o400); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		cleanup()
		return "", nil, err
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
		sum := sha256.Sum256(data)
		_, _ = h.Write([]byte(hex.EncodeToString(sum[:]) + "\n"))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// reportDiffBestEffort pushes the scrubbed Diff projection over BOTH the live Workroom
// Channel (`PushDiffUpdate`) when connected AND the authoritative HTTP PUT endpoint,
// surfacing errors instead of silently discarding them (P2-09).
func reportDiffProjection(
	ctx context.Context,
	rt *daemonRuntime,
	wsClient *workroom.Client,
	taskID string,
	snap agentswitch.GitSnapshot,
) error {
	if wsClient != nil {
		payload := map[string]any{
			"branch":        snap.Branch,
			"head":          snap.HEAD,
			"dirty":         snap.Dirty > 0,
			"changed_paths": snap.Dirty,
		}
		if snap.DiffStat != "" {
			if cleaned, err := rt.scrubText([]byte(snap.DiffStat)); err == nil {
				payload["diff_stat"] = string(cleaned)
			}
		}
		if snap.PatchPreview != "" {
			if cleaned, err := rt.scrubText([]byte(snap.PatchPreview)); err == nil {
				payload["patch_preview"] = string(cleaned)
			}
		}
		_ = wsClient.PushDiffUpdate(ctx, payload)
	}
	return pushScrubbedDiffProjection(ctx, rt, taskID, snap)
}
