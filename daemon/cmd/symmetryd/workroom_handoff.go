package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func runWorkroomSwitch(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom switch", flag.ContinueOnError)
	switchID := flags.String("switch", "", "switch UUID")
	worktreeID := flags.String("worktree", "", "Control worktree UUID")
	workroomID := flags.String("workroom", "", "optional workroom UUID for room-tail fallback context")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	fromRunID := flags.String("from-run", "", "prior writer run UUID")
	fromSession := flags.String("from-session", "", "prior harness session id")
	claimID := flags.String("claim", "", "prior writer claim UUID (fence verification)")
	generation := flags.Int64("generation", 0, "prior writer generation (fence verification)")
	runtimeEpoch := flags.Int64("runtime-epoch", 0, "prior writer runtime epoch (fence verification)")
	sourceProvider := flags.String("source-provider", "", "prior harness provider (codex|claude|pi|omp|opencode|dsh)")
	sourceOffset := flags.Int64("source-offset", 0, "daemon-observed source offset")
	targetKind := flags.String("target", "", "target agent harness kind")
	targetBinary := flags.String("target-binary", "", "optional target binary path for ccc --target-binary")
	contractText := flags.String("contract", "", "optional task contract summary for fallback seed")
	roomTailFile := flags.String("room-tail-file", "", "optional JSON file of scrubbed durable room tail turns for fallback seed")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *switchID == "" || *worktreeID == "" || *fromRunID == "" || *targetKind == "" {
		return errors.New("workroom switch requires --switch, --worktree, --from-run, and --target")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	identity, err := worktreeid.Resolve(ctx, *worktreePath)
	if err != nil {
		return fmt.Errorf("resolve worktree identity for switch: %w", err)
	}

	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	stagingRoot := filepath.Join(dataRoot, "switch-staging", rt.enrollment.Scope())
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return err
	}

	// P1-09 & P2-05: StopObserver validates the durable stop receipt against the full
	// `(local_worktree_id, from_run_id, claim_id, generation, runtime_epoch)` fence and
	// returns daemon-observed native source session & offset so Execute binds them
	// AFTER stop proof succeeds (not before!).
	stopObserver := func(stopCtx context.Context) (agentswitch.ObservedStopInfo, error) {
		release, err := rt.store.WorktreeReleaseFor(stopCtx, identity.WorktreeID, *fromRunID)
		if err != nil {
			return agentswitch.ObservedStopInfo{}, err
		}
		if release == nil || release.OSMechanism == "" || release.LaunchID == "" || release.ReceiptID == "" {
			return agentswitch.ObservedStopInfo{}, agentswitch.ErrStopUnproven
		}
		if *fromSession != "" && release.OwnerSessionID != "" && release.OwnerSessionID != *fromSession {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release session %q != requested %q", agentswitch.ErrStopUnproven, release.OwnerSessionID, *fromSession)
		}
		if *claimID != "" && release.ClaimID != "" && release.ClaimID != *claimID {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release claim_id %q != requested %q", agentswitch.ErrStopUnproven, release.ClaimID, *claimID)
		}
		if *generation > 0 && release.Generation > 0 && release.Generation != *generation {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release generation %d != requested %d", agentswitch.ErrStopUnproven, release.Generation, *generation)
		}
		if *runtimeEpoch > 0 && release.RuntimeEpoch != *runtimeEpoch {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release runtime_epoch %d != requested %d", agentswitch.ErrStopUnproven, release.RuntimeEpoch, *runtimeEpoch)
		}

		obsOffset := *sourceOffset
		if obsOffset == 0 && *workroomID != "" {
			if cursor, ok, err := rt.store.WorkroomCursor(stopCtx, *workroomID); err == nil && ok {
				obsOffset = cursor.AfterSeq
			}
		}
		return agentswitch.ObservedStopInfo{
			Proof: agentswitch.StopProof{
				WaitStopped: true,
				OSMechanism: release.OSMechanism,
			},
			SourceSession:  release.OwnerSessionID,
			SourceProvider: *sourceProvider,
			SourceOffset:   obsOffset,
			ClaimID:        release.ClaimID,
			Generation:     release.Generation,
			RuntimeEpoch:   release.RuntimeEpoch,
		}, nil
	}

	cccClient := agentswitch.NewClient()
	cccClient.TargetBinary = *targetBinary

	// P2-05: Load actual scrubbed durable room tail turns when provided (plus persisted cursor).
	var roomTurns []string
	if strings.TrimSpace(*roomTailFile) != "" {
		if rawTail, readErr := os.ReadFile(*roomTailFile); readErr == nil {
			var parsed []string
			if json.Unmarshal(rawTail, &parsed) == nil {
				for _, t := range parsed {
					if cleaned, sErr := rt.scrubText([]byte(t)); sErr == nil {
						roomTurns = append(roomTurns, string(cleaned))
					}
				}
			}
		}
	}
	if *workroomID != "" {
		if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
			roomTurns = append(roomTurns, fmt.Sprintf("Workroom %s cut at seq %d (redaction_version %d)", *workroomID, cursor.AfterSeq, cursor.RedactionVersion))
		}
	}

	result, execErr := agentswitch.Execute(ctx, agentswitch.Deps{
		Store:        rt.store,
		StopObserver: stopObserver,
		Converter:    cccClient,
		GitStatus:    agentswitch.GitStatus,
		StagingRoot:  stagingRoot,
	}, agentswitch.Request{
		SwitchID:        *switchID,
		WorktreeID:      *worktreeID,
		LocalWorktreeID: identity.WorktreeID,
		WorktreePath:    identity.Toplevel,
		StagingRoot:     stagingRoot,
		TargetKind:      *targetKind,
		FromRunID:       *fromRunID,
		FromSession:     *fromSession,
		ClaimID:         *claimID,
		Generation:      *generation,
		RuntimeEpoch:    *runtimeEpoch,
		Source: agentswitch.Source{
			Provider: *sourceProvider,
			ID:       *fromSession,
			Offset:   *sourceOffset,
		},
		Context: agentswitch.ContextInputs{
			Attribution: "Supervised switch handoff from run " + *fromRunID,
			Contract:    *contractText,
			RoomTurns:   roomTurns,
			TargetKind:  *targetKind,
		},
	})
	if result.Blocked {
		return execErr
	}

	// P1-06 & P1-09: Scrub BOTH stop-proof AND completion bodies ONCE into single canonical
	// scrubbed byte slices, atomically journal BOTH into SQLite in one transaction (zero
	// stop-only crash window, zero double-scrub divergence!), and send those EXACT bytes.
	rawStopPayload, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.switch_receipt",
		"switch_id":      *switchID,
		"worktree_id":    *worktreeID,
		"from_run_id":    *fromRunID,
		"stop_proof":     result.StopProof,
		"fidelity": map[string]any{
			"converted": result.Fidelity.Converted,
			"installed": false,
			"loaded":    false,
			"losses":    []string{},
		},
	})
	if err != nil {
		return err
	}

	outcome := "completed"
	if execErr != nil {
		outcome = "aborted"
	}
	rawCompletionBody, err := agentswitch.BuildCompletionBody(*switchID, *worktreeID, *fromRunID, result, outcome, execErr)
	if err != nil {
		return err
	}

	stopOutboxID := "stop_proof:" + *switchID
	completionOutboxID := "switch_completion:" + *switchID
	stopPayload, completionBody, err := rt.journalCanonicalOutboxPair(
		ctx,
		stopOutboxID, replay.StopProofKind(*switchID), rawStopPayload,
		completionOutboxID, replay.SwitchCompletionKind(*switchID), rawCompletionBody,
	)
	if err != nil {
		return err
	}

	if _, err := rt.client.SubmitReceipt(ctx, rt.token, "stop_proof", *switchID, stopPayload); err == nil {
		_ = rt.store.AckOutbox(ctx, stopOutboxID)
	} else {
		return fmt.Errorf("submit stop proof (journaled for replay): %w", err)
	}

	ack, err := rt.client.SubmitSwitchCompletion(ctx, rt.token, *switchID, completionBody)
	if err != nil {
		return fmt.Errorf("submit switch completion (journaled for replay): %w", err)
	}
	_ = rt.store.AckOutbox(ctx, completionOutboxID)

	// P1-01: When `-- <argv...>` is supplied, admit the EXACT `wake_request_id` emitted by
	// Control's switch completion (falling back to profile filter only if replay omitted it)
	// and pass `result.SeedPath` directly into B's launched turn!
	argv := flags.Args()
	if len(argv) > 0 && *workroomID != "" && ack.State == "completed" {
		admitReq := control.AdmitRequest{
			RequestID:          ack.WakeRequestID,
			TargetAgentProfile: *targetKind,
		}
		admitted, admitErr := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, admitReq)
		if admitErr != nil {
			return fmt.Errorf("admit replacement writer %s after switch: %w", *targetKind, admitErr)
		}
		return executeAdmittedTurn(ctx, rt, admitted, identity.Toplevel, result.SeedPath, argv, nil, stdout)
	}

	return writeJSON(stdout, map[string]any{
		"switch_id":       *switchID,
		"state":           ack.State,
		"wake_request_id": ack.WakeRequestID,
		"fidelity":        result.Fidelity,
		"seed_path":       result.SeedPath,
		"replayed":        ack.Replayed,
	})
}

func runWorkroomStageRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom stage-relay", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the physical worktree")
	taskID := flags.String("task", "", "optional task UUID to register staged candidate on Control")
	targetInstance := flags.String("target-instance", "", "optional target instance UUID for Control staging")
	bundleOut := flags.String("bundle-out", "", "optional path to export verified orphan candidate bundle")
	transferID := flags.String("transfer", "", "optional Control transfer UUID to verify committed consent before export")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	identity, err := worktreeid.Resolve(ctx, *path)
	if err != nil {
		return err
	}

	var rt *daemonRuntime
	if strings.TrimSpace(*taskID) != "" || strings.TrimSpace(*transferID) != "" {
		rt, err = openRuntimeAt(ctx, *statePath)
		if err != nil {
			return err
		}
		defer rt.close()
	}

	// Consent-bound export of an ALREADY staged candidate_oid: fetch Control's committed
	// transfer grant first and export THAT exact immutable orphan candidate_oid (never re-staging!).
	if strings.TrimSpace(*bundleOut) != "" && rt != nil && strings.TrimSpace(*transferID) != "" && strings.TrimSpace(*taskID) == "" {
		grant, gErr := rt.client.GetRelayTransfer(ctx, rt.token, *transferID)
		if gErr != nil {
			return fmt.Errorf("verify transfer consent before export: %w", gErr)
		}
		if !grant.Consented || grant.State != "consented" {
			return fmt.Errorf("refusing to export unconsented transfer %s (state=%s)", *transferID, grant.State)
		}
		entries, eErr := candidateEntriesFromManifest(grant.Manifest)
		if eErr != nil {
			return fmt.Errorf("decode consented transfer manifest: %w", eErr)
		}
		consented := agentswitch.RelayCandidate{
			CandidateOID:   grant.CandidateOID,
			ManifestSHA256: grant.FileManifestSHA256,
			Entries:        entries,
			ExcludedPaths:  grant.ExcludedPaths,
		}
		if err := agentswitch.ExportCandidateBundle(ctx, identity.Toplevel, consented, *bundleOut); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"transfer_id":          grant.TransferID,
			"candidate_oid":        grant.CandidateOID,
			"file_manifest_sha256": grant.FileManifestSHA256,
			"bundle_path":          *bundleOut,
		})
	}

	var stageOpts agentswitch.RelayStageOptions
	if rt != nil {
		stageOpts.Boundary = rt.boundary
	}
	candidate, err := agentswitch.StageRelayCandidate(ctx, identity.Toplevel, stageOpts)
	if err != nil {
		return err
	}

	if strings.TrimSpace(*bundleOut) != "" && strings.TrimSpace(*transferID) == "" {
		if err := agentswitch.ExportCandidateBundle(ctx, identity.Toplevel, candidate, *bundleOut); err != nil {
			return err
		}
	}

	if rt != nil && strings.TrimSpace(*taskID) != "" && strings.TrimSpace(*targetInstance) != "" {
		receipt, err := rt.client.StageRelayTransfer(ctx, rt.token, *taskID, control.RelayStageRequest{
			CandidateOID:       candidate.CandidateOID,
			FileManifestSHA256: candidate.ManifestSHA256,
			TargetInstanceID:   *targetInstance,
			Manifest:           map[string]any{"entries": candidate.Entries, "total_bytes": candidate.TotalBytes},
			ExcludedPaths:      candidate.ExcludedPaths,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"candidate": candidate,
			"transfer":  receipt,
		})
	}
	return writeJSON(stdout, candidate)
}

func candidateEntriesFromManifest(manifest map[string]any) ([]agentswitch.CandidateEntry, error) {
	rawEntries, ok := manifest["entries"]
	if !ok {
		return nil, errors.New("transfer manifest missing entries")
	}
	encoded, err := json.Marshal(rawEntries)
	if err != nil {
		return nil, err
	}
	var entries []agentswitch.CandidateEntry
	if err := json.Unmarshal(encoded, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// runWorkroomImportRelay fetches and verifies Control's committed consent-bound transfer
// grant (`GET /api/v2/relay-transfers/:transfer_id`) and destination physical worktree
// identity BEFORE touching ANY file in the destination checkout, then performs no-follow
// staged materialization and submits verified readback to Control (New P1, P2-09).
func runWorkroomImportRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom import-relay", flag.ContinueOnError)
	path := flags.String("path", ".", "destination physical worktree path")
	bundlePath := flags.String("bundle", "", "path to exported relay bundle")
	candidateOID := flags.String("candidate-oid", "", "consented candidate_oid (overridden by Control transfer grant when --transfer is set)")
	manifestSHA := flags.String("manifest-sha256", "", "consented file_manifest_sha256 (overridden by Control transfer grant when --transfer is set)")
	transferID := flags.String("transfer", "", "Control transfer UUID (required for consent-bound import)")
	targetWorktreeID := flags.String("worktree", "", "optional Control destination worktree UUID to assert")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}

	summary, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}

	expectedOID := *candidateOID
	expectedManifest := *manifestSHA
	resolvedControlWorktreeID := *targetWorktreeID

	var rt *daemonRuntime
	if strings.TrimSpace(*transferID) != "" {
		rt, err = openRuntimeAt(ctx, *statePath)
		if err != nil {
			return err
		}
		defer rt.close()

		// 1. Fetch & verify committed consent-bound transfer grant BEFORE touching any destination file!
		grant, err := rt.client.GetRelayTransfer(ctx, rt.token, *transferID)
		if err != nil {
			return fmt.Errorf("fetch relay transfer grant: %w", err)
		}
		if !grant.Consented || grant.State != "consented" {
			return fmt.Errorf("relay transfer %s is not consented (state=%s)", *transferID, grant.State)
		}
		if grant.TargetInstanceID != rt.instanceID() {
			return fmt.Errorf("relay transfer %s targets instance %s != local instance %s", *transferID, grant.TargetInstanceID, rt.instanceID())
		}
		if grant.ExpiresAt != "" {
			if exp, pErr := time.Parse(time.RFC3339Nano, grant.ExpiresAt); pErr == nil && time.Now().UTC().After(exp) {
				return fmt.Errorf("relay transfer %s consent expired at %s", *transferID, grant.ExpiresAt)
			}
		}

		// 2. Register/verify destination physical worktree with Control so the physical
		// `worktreeid.WorktreeID` is bound authoritatively to Control's destination worktree UUID!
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
		scrubbedReg, err := rt.scrubStructured(regBody)
		if err != nil {
			return err
		}
		wtAck, err := rt.client.RegisterWorktree(ctx, rt.token, rt.instanceID(), identity.WorktreeID, scrubbedReg)
		if err != nil {
			return fmt.Errorf("verify destination physical worktree with Control: %w", err)
		}
		if wtAck.LocalWorktreeID != identity.WorktreeID {
			return fmt.Errorf("Control destination worktree %q != physical %q", wtAck.LocalWorktreeID, identity.WorktreeID)
		}
		if resolvedControlWorktreeID != "" && wtAck.WorktreeID != "" && wtAck.WorktreeID != resolvedControlWorktreeID {
			return fmt.Errorf("supplied --worktree %q != Control registered worktree %q for physical %q", resolvedControlWorktreeID, wtAck.WorktreeID, identity.WorktreeID)
		}
		if wtAck.WorktreeID != "" {
			resolvedControlWorktreeID = wtAck.WorktreeID
		}

		// Pin expected candidate OID & manifest strictly to the committed Control grant!
		expectedOID = grant.CandidateOID
		expectedManifest = grant.FileManifestSHA256
	}

	// 3. Stage, verify manifest + modes, reject symlinks, and copy via os.OpenRoot (no-follow).
	imported, err := agentswitch.ImportCandidateBundle(ctx, identity.Toplevel, *bundlePath, expectedOID, expectedManifest)
	if err != nil {
		return err
	}

	if rt != nil && strings.TrimSpace(*transferID) != "" {
		if resolvedControlWorktreeID == "" {
			return errors.New("destination Control worktree UUID could not be resolved")
		}
		receipt, err := rt.client.CompleteRelayTransfer(ctx, rt.token, *transferID, control.RelayCompleteRequest{
			VerifiedCandidateOID:   imported.CandidateOID,
			VerifiedManifestSHA256: imported.ManifestSHA256,
			TargetWorktreeID:       resolvedControlWorktreeID,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"imported": imported,
			"transfer": receipt,
		})
	}
	return writeJSON(stdout, imported)
}
