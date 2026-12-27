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
	"github.com/wxxb789/symmetry/daemon/internal/inproc"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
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
	sourceProvider := flags.String("source-provider", "", "prior harness provider (codex|claude_code|pi|omp|opencode|dsh)")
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

	// P1-09 & P2-05: Fetch the matching authoritative Control switch handoff BEFORE
	// emitting stop proof or converting so fences, worktree identity, native source session,
	// and source boundary come from Control + verified local stop receipt (never bare flags!).
	handoff, hErr := rt.client.GetSwitchHandoff(ctx, rt.token, *switchID)
	if hErr != nil {
		return fmt.Errorf("fetch authoritative Control switch handoff %s: %w", *switchID, hErr)
	}
	if handoff.WorktreeID != *worktreeID || handoff.FromRunID != *fromRunID || handoff.ToAgentProfile != *targetKind {
		return fmt.Errorf("switch %s Control handoff mismatch (wt=%s run=%s target=%s)", *switchID, handoff.WorktreeID, handoff.FromRunID, handoff.ToAgentProfile)
	}
	if handoff.LocalWorktreeID != "" && handoff.LocalWorktreeID != identity.WorktreeID {
		return fmt.Errorf("switch %s physical worktree %q != Control handoff local_worktree_id %q", *switchID, identity.WorktreeID, handoff.LocalWorktreeID)
	}
	effectiveWorkroomID := *workroomID
	if effectiveWorkroomID == "" {
		effectiveWorkroomID = handoff.WorkroomID
	}
	expectedClaimID := *claimID
	if v, ok := handoff.FromFence["claim_id"].(string); ok && v != "" {
		if expectedClaimID != "" && expectedClaimID != v {
			return fmt.Errorf("switch %s --claim %q != Control handoff claim_id %q", *switchID, expectedClaimID, v)
		}
		expectedClaimID = v
	}
	expectedGeneration := *generation
	if v, ok := handoff.FromFence["generation"].(float64); ok && int64(v) > 0 {
		if expectedGeneration > 0 && expectedGeneration != int64(v) {
			return fmt.Errorf("switch %s --generation %d != Control handoff generation %d", *switchID, expectedGeneration, int64(v))
		}
		expectedGeneration = int64(v)
	}
	expectedEpoch := *runtimeEpoch
	if v, ok := handoff.FromFence["runtime_epoch"].(float64); ok {
		expectedEpoch = int64(v)
	}
	expectedLaunchID, _ := handoff.FromFence["launch_id"].(string)
	expectedReceiptID, _ := handoff.FromFence["receipt_id"].(string)
	nativeSourceSession := handoff.SourceSessionID
	if nativeSourceSession == "" {
		nativeSourceSession, _ = handoff.FromFence["owner_session_id"].(string)
	}
	if nativeSourceSession == "" {
		nativeSourceSession = *fromSession
	}
	nativeSourceOffset := handoff.SourceEndOffset
	if nativeSourceOffset == 0 {
		nativeSourceOffset = *sourceOffset
	}

	dataRoot, err := harnessDataRoot()
	if err != nil {
		return err
	}
	stagingRoot := filepath.Join(dataRoot, "switch-staging", rt.enrollment.Scope())
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return err
	}

	// P1-01, P1-08 & P2-05: Wire a REAL live relay sink for this workroom so fallback
	// receives real `TailTurns` and replacement writer B runs with live relay supervision!
	sink := newWorkroomTimelineSink(stdout)
	var liveClient *workroom.Client
	if effectiveWorkroomID != "" {
		var stopRelay func()
		var relayErr error
		liveClient, _, stopRelay, relayErr = startWorkroomLiveRelay(ctx, rt, effectiveWorkroomID, sink)
		if relayErr != nil {
			return relayErr
		}
		defer stopRelay()
	}

	// P1-09 & P2-05: StopObserver validates the durable stop receipt against the full
	// `(local_worktree_id, from_run_id, owner_session_id, claim_id, generation, runtime_epoch,
	// launch_id, receipt_id)` fence from Control + local OS stop receipt, and forwards the
	// complete StopProof (including `*int64` RuntimeEpoch so `0` is NEVER omitted!) to Control!
	stopObserver := func(stopCtx context.Context) (agentswitch.ObservedStopInfo, error) {
		release, err := rt.store.WorktreeReleaseFor(stopCtx, identity.WorktreeID, *fromRunID)
		if err != nil {
			return agentswitch.ObservedStopInfo{}, err
		}
		if release == nil || release.OSMechanism == "" || release.LaunchID == "" || release.ReceiptID == "" {
			return agentswitch.ObservedStopInfo{}, agentswitch.ErrStopUnproven
		}
		// P1-01: If the prior writer's final GitStatus/Diff evidence capture was interrupted
		// (`EvidencePending == true`), reconcile and capture both Git status/content digest
		// AND Diff projection BEFORE submitting stop proof or completion!
		if release.EvidencePending {
			if release.WorktreePath == "" {
				release.WorktreePath = identity.Toplevel
			}
			if release.TaskID == "" {
				release.TaskID = handoff.TaskID
			}
			if _, recErr := reconcilePendingWorktreeEvidence(stopCtx, rt, release); recErr != nil {
				return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: prior writer evidence capture pending: %v", agentswitch.ErrStopUnproven, recErr)
			}
		}
		if release.ClaimID == "" || release.Generation <= 0 || release.OwnerSessionID == "" {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: durable stop receipt missing complete fence or owner_session_id", agentswitch.ErrStopUnproven)
		}
		if expectedLaunchID != "" && release.LaunchID != expectedLaunchID {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release launch_id %q != Control fence %q", agentswitch.ErrStopUnproven, release.LaunchID, expectedLaunchID)
		}
		if expectedReceiptID != "" && release.ReceiptID != expectedReceiptID {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release receipt_id %q != Control fence %q", agentswitch.ErrStopUnproven, release.ReceiptID, expectedReceiptID)
		}
		if expectedClaimID != "" && release.ClaimID != expectedClaimID {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release claim_id %q != Control fence %q", agentswitch.ErrStopUnproven, release.ClaimID, expectedClaimID)
		}
		if expectedGeneration > 0 && release.Generation != expectedGeneration {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release generation %d != Control fence %d", agentswitch.ErrStopUnproven, release.Generation, expectedGeneration)
		}
		if release.RuntimeEpoch != expectedEpoch {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release runtime_epoch %d != Control fence %d", agentswitch.ErrStopUnproven, release.RuntimeEpoch, expectedEpoch)
		}
		// P1-09: ALWAYS compare the durable local release's OwnerSessionID against the
		// authoritative source session (NEVER transplanting handoff fields into the observation!).
		if nativeSourceSession != "" && release.OwnerSessionID != nativeSourceSession {
			return agentswitch.ObservedStopInfo{}, fmt.Errorf("%w: release owner_session_id %q != authoritative source session %q", agentswitch.ErrStopUnproven, release.OwnerSessionID, nativeSourceSession)
		}

		epochVal := release.RuntimeEpoch
		return agentswitch.ObservedStopInfo{
			Proof: agentswitch.StopProof{
				WaitStopped:    true,
				OSMechanism:    release.OSMechanism,
				LaunchID:       release.LaunchID,
				ReceiptID:      release.ReceiptID,
				OwnerSessionID: release.OwnerSessionID,
				ClaimID:        release.ClaimID,
				Generation:     release.Generation,
				RuntimeEpoch:   &epochVal,
			},
			SourceSession:  release.OwnerSessionID,
			SourceProvider: *sourceProvider,
			SourceOffset:   nativeSourceOffset,
			ClaimID:        release.ClaimID,
			Generation:     release.Generation,
			RuntimeEpoch:   release.RuntimeEpoch,
		}, nil
	}

	cccClient := agentswitch.NewClient()
	if cccBin := strings.TrimSpace(os.Getenv("SYMMETRY_CCC_BIN")); cccBin != "" {
		cccClient.Binary = cccBin
	}
	cccClient.TargetBinary = *targetBinary

	// P2-05: Load authoritative Task Contract + Plan + scrubbed TailTurns directly from
	// Control's switch handoff response (falling back to CLI flags/live sink/file if supplied)!
	effectiveContract := strings.TrimSpace(handoff.Contract)
	if strings.TrimSpace(*contractText) != "" {
		if effectiveContract != "" {
			effectiveContract += "\n" + strings.TrimSpace(*contractText)
		} else {
			effectiveContract = strings.TrimSpace(*contractText)
		}
	}
	var effectivePlan []string
	for _, item := range handoff.Plan {
		if cleaned, sErr := rt.scrubText([]byte(item)); sErr == nil {
			effectivePlan = append(effectivePlan, string(cleaned))
		}
	}
	var roomTurns []string
	for _, t := range handoff.TailTurns {
		if cleaned, sErr := rt.scrubText([]byte(t)); sErr == nil {
			roomTurns = append(roomTurns, string(cleaned))
		}
	}
	if liveTail := sink.TailTurns(12); len(liveTail) > 0 {
		for _, t := range liveTail {
			if cleaned, sErr := rt.scrubText([]byte(t)); sErr == nil {
				roomTurns = append(roomTurns, string(cleaned))
			}
		}
	}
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
	if effectiveWorkroomID != "" {
		if cursor, ok, err := rt.store.WorkroomCursor(ctx, effectiveWorkroomID); err == nil && ok {
			roomTurns = append(roomTurns, fmt.Sprintf("Workroom %s cut at seq %d (redaction_version %d)", effectiveWorkroomID, cursor.AfterSeq, cursor.RedactionVersion))
		}
	}

	result, execErr := agentswitch.Execute(ctx, agentswitch.Deps{
		Store:        rt.store,
		StopObserver: stopObserver,
		Converter:    cccClient,
		GitStatus:    agentswitch.GitStatus,
		Boundary:     rt.boundary,
		StagingRoot:  stagingRoot,
	}, agentswitch.Request{
		SwitchID:        *switchID,
		WorktreeID:      *worktreeID,
		LocalWorktreeID: identity.WorktreeID,
		WorkroomID:      effectiveWorkroomID,
		RoomSeqCut:      handoff.RoomSeqCut,
		WorktreePath:    identity.Toplevel,
		StagingRoot:     stagingRoot,
		TargetKind:      *targetKind,
		FromRunID:       *fromRunID,
		FromSession:     nativeSourceSession,
		LaunchID:        expectedLaunchID,
		ClaimID:         expectedClaimID,
		Generation:      expectedGeneration,
		RuntimeEpoch:    expectedEpoch,
		Source: agentswitch.Source{
			Provider: *sourceProvider,
			ID:       nativeSourceSession,
			Offset:   nativeSourceOffset,
		},
		Context: agentswitch.ContextInputs{
			Attribution: "Supervised switch handoff from run " + *fromRunID,
			Contract:    effectiveContract,
			Plan:        effectivePlan,
			RoomTurns:   roomTurns,
			TargetKind:  *targetKind,
		},
	})
	if result.Blocked {
		return execErr
	}
	if result.SeedPath != "" {
		sink.TrackSeedArtifact(result.SeedPath, handoff.RoomSeqCut, nil)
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

	if _, err := rt.client.SubmitReceipt(ctx, rt.token, "stop_proof", *switchID, stopPayload); err != nil {
		return fmt.Errorf("submit stop proof (journaled for replay): %w", err)
	}
	if err := acknowledgeSwitchStopProofRelease(ctx, rt.store, rt.enrollment.Scope(), identity.WorktreeID, *fromRunID, result.StopProof); err != nil {
		return fmt.Errorf("acknowledge local worktree release after switch stop proof: %w", err)
	}
	_ = rt.store.AckOutbox(ctx, stopOutboxID)

	ack, err := rt.client.SubmitSwitchCompletion(ctx, rt.token, *switchID, completionBody)
	if err != nil {
		return fmt.Errorf("submit switch completion (journaled for replay): %w", err)
	}
	_ = rt.store.AckOutbox(ctx, completionOutboxID)

	// P1-01 & P2-05: When `-- <argv...>` is supplied, admit the EXACT `wake_request_id`
	// emitted by Control's switch completion, pass the REAL live relay sink & client
	// (NEVER nil!), and wire BOTH fallback `result.SeedPath` AND converted `stagingHome`
	// directly into replacement writer B, then submit the native `resumed` update AFTER B
	// actually launches and consumes the seed!
	argv := flags.Args()
	if len(argv) > 0 && effectiveWorkroomID != "" && ack.State == "completed" {
		bLaunchID := newLaunchIncarnationID()
		bReceiptID := newLaunchIncarnationID()
		admitReq := control.AdmitRequest{
			RequestID:          ack.WakeRequestID,
			TargetAgentProfile: *targetKind,
			LaunchID:           bLaunchID,
			ReceiptID:          bReceiptID,
		}
		admitted, admitErr := rt.client.AdmitWorkroomRequest(ctx, rt.token, effectiveWorkroomID, admitReq)
		if admitErr != nil {
			return fmt.Errorf("admit replacement writer %s after switch: %w", *targetKind, admitErr)
		}
		convertedHome := ""
		if result.Fidelity.Converted && result.Fidelity.Installed {
			convertedHome = filepath.Join(stagingRoot, *switchID)
		}
		turnOutcome, turnErr := executeAdmittedTurn(ctx, rt, admitted, identity.Toplevel, result.SeedPath, convertedHome, bLaunchID, argv, sink, liveClient, stdout)
		// P2-05: Only report `resumed: true` when B actually ran a real native converted
		// session (NOT Constructed Context fallback, NOT on embedded process error!) with
		// an adapter-observed native session ID matching the seeded target session, AND
		// omit / do NOT send `resumed: false` when native observation is merely unavailable!
		if result.Fidelity.Converted && result.Fidelity.Installed && result.Fidelity.Loaded &&
			turnErr == nil && turnOutcome.ProcessExitErr == nil && turnOutcome.ObservedSessionID != "" {
			nativeResumed := result.Fidelity.SeededTargetSession == "" || turnOutcome.ObservedSessionID == result.Fidelity.SeededTargetSession
			resumePayload := map[string]any{
				"run_id":            admitted.RunID,
				"turn_id":           turnOutcome.TurnID,
				"native_session_id": turnOutcome.ObservedSessionID,
				"resumed":           nativeResumed,
			}
			rawResume, mErr := json.Marshal(resumePayload)
			if mErr == nil {
				scrubbedResume, sErr := rt.scrubStructured(rawResume)
				if sErr != nil && turnErr == nil {
					return fmt.Errorf("scrub switch resumed payload: %w", sErr)
				}
				if sErr == nil {
					resumeOutboxID := "switch_resumed:" + *switchID
					if jErr := rt.journalOutbox(ctx, resumeOutboxID, replay.SwitchResumedKind(*switchID), scrubbedResume); jErr != nil && turnErr == nil {
						return fmt.Errorf("journal switch resumed outbox: %w", jErr)
					}
					if rErr := rt.client.SubmitSwitchResumedBody(ctx, rt.token, *switchID, scrubbedResume); rErr != nil {
						if turnErr == nil {
							return fmt.Errorf("record verified switch resumed state (journaled for replay): %w", rErr)
						}
					} else {
						_ = rt.store.AckOutbox(ctx, resumeOutboxID)
					}
				}
			}
		}
		return turnErr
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

// admitSwitchTargetWriter is the switch-target writer entry point: it uses the
// same journaled local reservation and UUIDv7 claim_id admission as interactive
// and GDD writer entries.
func admitSwitchTargetWriter(ctx context.Context, rt *daemonRuntime, workroomID, wakeRequestID, targetKind, localWorktreeID string) (*control.AdmittedRun, func(), error) {
	return admitWorkroom(ctx, rt, workroomID, control.AdmitRequest{
		RequestID: wakeRequestID, TargetAgentProfile: targetKind, LocalWorktreeID: localWorktreeID,
	})
}

// acknowledgeSwitchStopProofRelease acknowledges the exact local `worktree_releases`
// row (and clears only the matching `local_worktree_locks` row + stopped run-env dir)
// ONLY AFTER Control durably accepted the matching switch stop-proof or completion.
// Missing local release rows are ignored so a switch without a local release record
// (or an already-acknowledged replay) stays idempotent.
func acknowledgeSwitchStopProofRelease(
	ctx context.Context,
	store *state.Store,
	enrollmentScope string,
	localWorktreeID string,
	fromRunID string,
	proof agentswitch.StopProof,
) error {
	if store == nil || localWorktreeID == "" || fromRunID == "" || proof.LaunchID == "" || proof.ReceiptID == "" ||
		proof.OwnerSessionID == "" || proof.ClaimID == "" || proof.Generation <= 0 || proof.RuntimeEpoch == nil {
		return nil
	}
	release, err := store.WorktreeReleaseFor(ctx, localWorktreeID, fromRunID)
	if err != nil {
		return err
	}
	if release == nil || release.LaunchID != proof.LaunchID || release.ReceiptID != proof.ReceiptID ||
		release.OwnerSessionID != proof.OwnerSessionID || release.ClaimID != proof.ClaimID ||
		release.Generation != proof.Generation || release.RuntimeEpoch != *proof.RuntimeEpoch {
		return nil
	}
	if enrollmentScope != "" {
		if err := purgeStaleLaunchRunEnv(enrollmentScope, release.OwnerRunID, release.LaunchID); err != nil {
			return fmt.Errorf("purge stopped launch run-env for run %s launch %s: %w", release.OwnerRunID, release.LaunchID, err)
		}
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, localWorktreeID, fromRunID, release.LaunchID, release.ReceiptID, utcNow()); err != nil {
		if errors.Is(err, state.ErrWorktreeReleaseNotProven) {
			return nil
		}
		return err
	}
	return nil
}

// settleSwitchStopProofReleaseForRunner reconciles the matching local `worktree_releases`
// row during `symmetryd recover` once Control durably accepts a replayed `stop_proof` or
// `switch_completion` outbox receipt.
func settleSwitchStopProofReleaseForRunner(rt *daemonRuntime) replay.ReceiptAcceptedHook {
	return func(ctx context.Context, kind, switchID string, body []byte) error {
		if kind != replay.StopProofKindPrefix && kind != replay.SwitchCompletionKindPrefix {
			return nil
		}
		var envelope struct {
			FromRunID string                `json:"from_run_id"`
			StopProof agentswitch.StopProof `json:"stop_proof"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil || envelope.FromRunID == "" {
			return nil
		}
		attempt, err := rt.store.SwitchSeedAttempt(ctx, switchID)
		if err != nil || attempt == nil || attempt.LocalWorktreeID == "" {
			return err
		}
		// VerifyAndBindEnrollmentScope checks the active scope non-destructively so
		// recover fails closed on empty/mismatched scopes instead of deleting pending rows.
		if err := rt.store.VerifyAndBindEnrollmentScope(ctx, rt.enrollment.Scope()); err != nil {
			return err
		}
		return acknowledgeSwitchStopProofRelease(ctx, rt.store, rt.enrollment.Scope(), attempt.LocalWorktreeID, envelope.FromRunID, envelope.StopProof)
	}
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
	if strings.TrimSpace(*bundleOut) != "" {
		// R3 New P1 & P2-09: Exporting a relay bundle ALWAYS requires `--transfer` with
		// committed consent AND verified source instance + physical worktree identity!
		if strings.TrimSpace(*transferID) == "" {
			return errors.New("stage-relay --bundle-out requires --transfer to verify committed consent before export")
		}
		if rt == nil {
			return errors.New("stage-relay --bundle-out requires an enrolled daemon runtime")
		}
		grant, gErr := rt.client.GetRelayTransfer(ctx, rt.token, *transferID)
		if gErr != nil {
			return fmt.Errorf("verify transfer consent before export: %w", gErr)
		}
		if !grant.Consented || (grant.State != "consented" && grant.State != "reserved") {
			return fmt.Errorf("refusing to export unconsented transfer %s (state=%s)", *transferID, grant.State)
		}
		if grant.SourceInstanceID != rt.instanceID() {
			return fmt.Errorf("refusing to export transfer %s: source_instance_id %s != local instance %s", *transferID, grant.SourceInstanceID, rt.instanceID())
		}
		if grant.SourceLocalWorktreeID != "" && grant.SourceLocalWorktreeID != identity.WorktreeID {
			return fmt.Errorf("refusing to export transfer %s: physical worktree %q != authorized source %q", *transferID, identity.WorktreeID, grant.SourceLocalWorktreeID)
		}
		if grant.ExpiresAt != "" {
			if exp, pErr := time.Parse(time.RFC3339Nano, grant.ExpiresAt); pErr == nil && time.Now().UTC().After(exp) {
				return fmt.Errorf("refusing to export expired transfer %s (expired_at=%s)", *transferID, grant.ExpiresAt)
			}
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

// relayImportGuard serializes relay imports per destination worktree inside the
// resident daemon.
var relayImportGuard = inproc.NewGuard()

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
	// R3 New P1: Destination import ALWAYS requires `--transfer` so consent grant verification
	// and destination writer fencing ALWAYS happen BEFORE mutating a single destination byte!
	if strings.TrimSpace(*transferID) == "" {
		return errors.New("workroom import-relay requires --transfer to verify committed consent before mutating destination")
	}

	summary, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}

	resolvedControlWorktreeID := *targetWorktreeID

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	// R3 New P1: Claim the destination import guard BEFORE reading the recovery
	// journal or inspecting expired `reserved` grants so a concurrent caller can NEVER
	// observe a missing journal and abort an active import's reservation!
	releaseImport, importClaimed := relayImportGuard.TryAcquire(identity.WorktreeID)
	if !importClaimed {
		return fmt.Errorf("destination worktree %s already has a live relay import", identity.WorktreeID)
	}
	defer releaseImport()

	importFenceID := "relay-import:" + *transferID
	releaseLocalFence := func() error {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancel()
		err := rt.store.ReleaseLocalWorktreeLock(relCtx, identity.WorktreeID, importFenceID)
		if err != nil && errors.Is(err, state.ErrWorktreeLockOwner) {
			return nil
		}
		return err
	}

	// 1. Fetch & verify committed consent-bound transfer grant BEFORE touching any destination file!
	grant, err := rt.client.GetRelayTransfer(ctx, rt.token, *transferID)
	if err != nil {
		return fmt.Errorf("fetch relay transfer grant: %w", err)
	}
	// R3 New P1: Check whether a prior interrupted crash left a local recovery journal
	// UNDER the destination OS lock BEFORE rejecting expiry so an expired-but-unsettled
	// `reserved` transfer can ALWAYS recover/reconcile/roll back cleanly under the fence!
	recoveryRoot := filepath.Join(filepath.Dir(rt.store.Path()), "relay-recovery")
	priorJournal, jLoadErr := agentswitch.LoadRelayRecoveryJournal(ctx, rt.store, *transferID)
	if jLoadErr != nil {
		return fmt.Errorf("load prior relay recovery journal: %w", jLoadErr)
	}

	if grant.TargetInstanceID != rt.instanceID() {
		return fmt.Errorf("relay transfer %s targets instance %s != local instance %s", *transferID, grant.TargetInstanceID, rt.instanceID())
	}

	// If a prior crash left a recovery journal AND grant is reserved/expired/aborted/transferred,
	// allow re-entering the local fence to reconcile/recover cleanly!
	if priorJournal != nil && (grant.State == "reserved" || grant.State == "rolling_back" || grant.State == "expired" || grant.State == "aborted" || grant.State == "transferred") {
		// R3 New P1: Bind crash recovery strictly to the exact destination checkout recorded
		// in the recovery journal (never locking one checkout while restoring another!).
		journalIdentity, jIdErr := worktreeid.Resolve(ctx, priorJournal.DestDir)
		if jIdErr != nil {
			return fmt.Errorf("resolve recovery journal destination worktree %q: %w", priorJournal.DestDir, jIdErr)
		}
		if journalIdentity.WorktreeID != identity.WorktreeID ||
			(priorJournal.LocalWorktreeID != "" && priorJournal.LocalWorktreeID != identity.WorktreeID) {
			return fmt.Errorf("recovery journal destination worktree %q (%s) != --path worktree %q (%s)", priorJournal.DestDir, journalIdentity.WorktreeID, identity.Toplevel, identity.WorktreeID)
		}
		if grant.VerifiedTargetWorktreeID != "" && priorJournal.ControlWorktreeID != "" && grant.VerifiedTargetWorktreeID != priorJournal.ControlWorktreeID {
			return fmt.Errorf("recovery journal Control worktree %q != grant target worktree %q", priorJournal.ControlWorktreeID, grant.VerifiedTargetWorktreeID)
		}

		claimed, cErr := rt.store.ReclaimLocalWorktreeSwitchLock(ctx, identity.WorktreeID, importFenceID, "relay-import", importFenceID)
		if cErr != nil {
			return fmt.Errorf("reclaim destination local writer fence for recovery: %w", cErr)
		}
		if !claimed {
			return agentswitch.ErrWorktreeBusy
		}

		rec, recErr := rt.client.ReconcileRelayTransfer(ctx, rt.token, *transferID)
		if recErr != nil {
			return fmt.Errorf("reconcile interrupted relay transfer %s: %w", *transferID, recErr)
		}
		if rec.State == "transferred" {
			// R3 New P1: Release the local SQLite fence FIRST (bounded fresh context, checking
			// errors) and ONLY remove the recovery journal AFTER the local fence is cleanly cleared!
			if relErr := releaseLocalFence(); relErr != nil {
				return fmt.Errorf("release local fence after recovered transfer %s (journal retained): %w", *transferID, relErr)
			}
			_ = agentswitch.DeleteRelayRecoveryJournal(ctx, rt.store, *transferID)
			_ = os.RemoveAll(priorJournal.BackupDir)
			return writeJSON(stdout, map[string]any{
				"recovered": true,
				"transfer": control.RelayCompleteReceipt{
					TransferID:   *transferID,
					State:        "transferred",
					CandidateOID: rec.CandidateOID,
					Replayed:     true,
				},
			})
		}
		// R3 New P1: Skip reapplying backups when the durable journal already persisted
		// `RollbackCompleted: true` (e.g., crash after local rollback succeeded and before
		// Control abort or local SQLite fence cleanup finished)!
		if !priorJournal.RollbackCompleted {
			if rbErr := agentswitch.RollbackFromRecoveryJournal(priorJournal); rbErr != nil {
				// R3 New P1: Do NOT release the local SQLite fence or Control reservation if rollback fails!
				return fmt.Errorf("rollback interrupted relay import %s (backup & fences retained): %w", *transferID, rbErr)
			}
			if mkErr := agentswitch.MarkRelayRecoveryRollbackCompleted(ctx, rt.store, priorJournal); mkErr != nil {
				return fmt.Errorf("persist rollback_completed marker for transfer %s: %w", *transferID, mkErr)
			}
		}
		finalRec, finalErr := rt.client.ReconcileRelayTransfer(ctx, rt.token, *transferID, true)
		if finalErr != nil || finalRec == nil || finalRec.State != "aborted" {
			return fmt.Errorf("finalize aborted relay transfer %s after rollback (fences retained): %v", *transferID, finalErr)
		}
		if relErr := releaseLocalFence(); relErr != nil {
			return fmt.Errorf("release local fence after rollback of %s (journal retained): %w", *transferID, relErr)
		}
		_ = agentswitch.DeleteRelayRecoveryJournal(ctx, rt.store, *transferID)
		_ = os.RemoveAll(priorJournal.BackupDir)
		return fmt.Errorf("interrupted relay transfer %s reconciled to %s and destination cleanly restored", *transferID, finalRec.State)
	}

	// Helper to register/verify the locked physical `--path` worktree on Control and obtain its
	// authoritative Control worktree UUID BEFORE any no-journal reconciliation or reservation!
	resolveLockedControlWorktree := func() (*control.WorktreeAck, string, error) {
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
			return nil, "", err
		}
		scrubbedReg, err := rt.scrubStructured(regBody)
		if err != nil {
			return nil, "", err
		}
		wtAck, err := rt.client.RegisterWorktree(ctx, rt.token, rt.instanceID(), identity.WorktreeID, scrubbedReg)
		if err != nil {
			return nil, "", fmt.Errorf("verify destination physical worktree with Control: %w", err)
		}
		if wtAck.LocalWorktreeID != identity.WorktreeID {
			return nil, "", fmt.Errorf("Control destination worktree %q != physical %q", wtAck.LocalWorktreeID, identity.WorktreeID)
		}
		ctrlWT := resolvedControlWorktreeID
		if ctrlWT != "" && wtAck.WorktreeID != "" && wtAck.WorktreeID != ctrlWT {
			return nil, "", fmt.Errorf("supplied --worktree %q != Control registered worktree %q for physical %q", ctrlWT, wtAck.WorktreeID, identity.WorktreeID)
		}
		if wtAck.WorktreeID != "" {
			ctrlWT = wtAck.WorktreeID
		}
		if ctrlWT == "" {
			return nil, "", errors.New("destination Control worktree UUID could not be resolved")
		}
		return wtAck, ctrlWT, nil
	}

	// Helper to transition reserved -> rolling_back -> aborted safely under the destination OS lock
	// ONLY AFTER proving the locked physical `--path` worktree matches `grant.VerifiedTargetWorktreeID`,
	// AND clear any pre-journal local SQLite fence for this exact transfer!
	abortUnmutatedReservation := func(lockedControlWT string) error {
		if grant.VerifiedTargetWorktreeID != "" && lockedControlWT != grant.VerifiedTargetWorktreeID {
			return fmt.Errorf("refusing to reconcile transfer %s reserved for worktree %q while holding lock on %q", *transferID, grant.VerifiedTargetWorktreeID, lockedControlWT)
		}
		if grant.State != "aborted" {
			if _, err := rt.client.ReconcileRelayTransfer(ctx, rt.token, *transferID, false); err != nil {
				return err
			}
			if _, err := rt.client.ReconcileRelayTransfer(ctx, rt.token, *transferID, true); err != nil {
				return err
			}
		}
		return releaseLocalFence()
	}

	// 2. Register/verify destination physical worktree with Control BEFORE any no-journal
	// reconciliation/abort OR new reservation so another checkout on the same instance can NEVER
	// reconcile or clear a reservation while the real destination importer holds its lock!
	wtAck, ctrlWT, err := resolveLockedControlWorktree()
	if err != nil {
		return err
	}
	resolvedControlWorktreeID = ctrlWT

	// R3 New P1: If a prior crash or pre-journal failure left the transfer in `aborted`,
	// `rolling_back`, or `expired` with NO local recovery journal (zero destination files were
	// mutated), verify the locked physical checkout matches `grant.VerifiedTargetWorktreeID`
	// BEFORE calling Control reconcile/abort AND clear any stranded pre-journal SQLite fence!
	if priorJournal == nil && (grant.State == "aborted" || grant.State == "rolling_back" || (grant.State == "expired" && grant.VerifiedTargetWorktreeID != "")) {
		if abErr := abortUnmutatedReservation(resolvedControlWorktreeID); abErr != nil {
			return fmt.Errorf("abort interrupted pre-journal relay transfer %s: %w", *transferID, abErr)
		}
		return fmt.Errorf("relay transfer %s was interrupted before destination mutation and has been aborted (state=%s)", *transferID, grant.State)
	}

	// Normal (non-recovery) path requires active committed consent or same-transfer reservation within expiry.
	if !grant.Consented || (grant.State != "consented" && grant.State != "reserved") {
		return fmt.Errorf("relay transfer %s is not consented (state=%s)", *transferID, grant.State)
	}
	if grant.ExpiresAt != "" {
		if exp, pErr := time.Parse(time.RFC3339Nano, grant.ExpiresAt); pErr == nil && time.Now().UTC().After(exp) {
			if grant.State == "reserved" {
				if abErr := abortUnmutatedReservation(resolvedControlWorktreeID); abErr != nil {
					return fmt.Errorf("relay transfer %s consent expired at %s (cleanup failed: %w)", *transferID, grant.ExpiresAt, abErr)
				}
			}
			return fmt.Errorf("relay transfer %s consent expired at %s", *transferID, grant.ExpiresAt)
		}
	}
	if *candidateOID != "" && *candidateOID != grant.CandidateOID {
		return fmt.Errorf("supplied --candidate-oid %q != consented %q", *candidateOID, grant.CandidateOID)
	}
	if *manifestSHA != "" && *manifestSHA != grant.FileManifestSHA256 {
		return fmt.Errorf("supplied --manifest-sha256 %q != consented %q", *manifestSHA, grant.FileManifestSHA256)
	}

	if wtAck.State != "" && wtAck.State != "unclaimed" {
		return fmt.Errorf("destination worktree %q is currently claimed (state=%s)", identity.WorktreeID, wtAck.State)
	}

	// 3. Acquire local destination SQLite writer fence (import guard already held above!)
	// BEFORE mutating a single byte of the destination checkout so no local writer can race,
	// allowing re-entry of the SAME `relay-import:<transfer_id>` fence on crash recovery (R3 New P1)!
	claimed, err := rt.store.ReclaimLocalWorktreeSwitchLock(ctx, identity.WorktreeID, importFenceID, "relay-import", importFenceID)
	if err != nil {
		return fmt.Errorf("acquire destination local writer fence: %w", err)
	}
	if !claimed {
		return agentswitch.ErrWorktreeBusy
	}

	// 4. R3 New P1: Pre-commit Control reservation (validating source binding, expiry, consent,
	// and BOTH claim rows) BEFORE mutating a single destination file!
	if grant.State == "reserved" && grant.VerifiedTargetWorktreeID != "" && grant.VerifiedTargetWorktreeID != resolvedControlWorktreeID {
		_ = releaseLocalFence()
		return fmt.Errorf("relay transfer %s is reserved for worktree %q != %q", *transferID, grant.VerifiedTargetWorktreeID, resolvedControlWorktreeID)
	}
	if _, err := rt.client.ReserveRelayTransfer(ctx, rt.token, *transferID, control.RelayReserveRequest{
		TargetWorktreeID: resolvedControlWorktreeID,
	}); err != nil {
		_ = releaseLocalFence()
		return fmt.Errorf("reserve relay transfer on Control before destination mutation: %w", err)
	}

	imported, rollbackDest, cleanupBackup, err := agentswitch.ImportCandidateBundleRecoverable(
		ctx, identity.Toplevel, *bundlePath, grant.CandidateOID, grant.FileManifestSHA256, *transferID, rt.store, recoveryRoot,
		identity.WorktreeID, resolvedControlWorktreeID,
	)
	if err != nil {
		if finErr := finalizeRolledBackTransfer(ctx, rt, *transferID, releaseLocalFence, nil); finErr != nil {
			return fmt.Errorf("%w (recovery fence retained: %v)", err, finErr)
		}
		return err
	}

	receipt, err := rt.client.CompleteRelayTransfer(ctx, rt.token, *transferID, control.RelayCompleteRequest{
		VerifiedCandidateOID:   imported.CandidateOID,
		VerifiedManifestSHA256: imported.ManifestSHA256,
		TargetWorktreeID:       resolvedControlWorktreeID,
	})
	if err != nil {
		// R3 New P1: On ambiguous completion failure, call Control's serialized atomic
		// `POST /api/v2/relay-transfers/:transfer_id/reconcile` (under transfer row lock!)
		// so Control atomically decides EITHER "already transferred" (keep promoted checkout!)
		// OR "rolling_back" (keep Control's reservation fence active UNTIL local rollback succeeds!).
		rec, recErr := rt.client.ReconcileRelayTransfer(ctx, rt.token, *transferID)
		if recErr == nil && rec != nil && rec.State == "transferred" &&
			(rec.VerifiedTargetWorktreeID == "" || rec.VerifiedTargetWorktreeID == resolvedControlWorktreeID) {
			if relErr := releaseLocalFence(); relErr != nil {
				return fmt.Errorf("release local fence after reconciled transfer %s (journal retained): %w", *transferID, relErr)
			}
			cleanupBackup()
			return writeJSON(stdout, map[string]any{
				"imported": imported,
				"transfer": control.RelayCompleteReceipt{
					TransferID:   *transferID,
					State:        "transferred",
					CandidateOID: imported.CandidateOID,
					Replayed:     true,
				},
			})
		}
		if recErr != nil || rec == nil || (rec.State != "rolling_back" && rec.State != "aborted") {
			// Control did NOT atomically confirm rolling_back/aborted: retain backup + journal + local fence!
			return fmt.Errorf("complete relay transfer outcome ambiguous (%w); reconcile failed (%v); backup & journal retained for %s", err, recErr, *transferID)
		}
		if rbErr := rollbackDest(); rbErr != nil {
			// R3 New P1: Do NOT delete backup, recovery journal, local SQLite fence, or Control reservation if rollback fails!
			return fmt.Errorf("complete relay transfer rejected (%w) and destination rollback failed (%v); recovery journal & fences retained for %s", err, rbErr, *transferID)
		}
		jLoaded, jErr := agentswitch.LoadRelayRecoveryJournal(ctx, rt.store, *transferID)
		if jErr != nil || jLoaded == nil {
			return fmt.Errorf("complete relay transfer rolled back locally after (%w) but loading recovery journal %s failed (%v); backup & fences retained", err, *transferID, jErr)
		}
		if mkErr := agentswitch.MarkRelayRecoveryRollbackCompleted(ctx, rt.store, jLoaded); mkErr != nil {
			return fmt.Errorf("complete relay transfer rolled back locally after (%w) but persisting rollback_completed marker failed (%v); backup & fences retained", err, mkErr)
		}
		if finErr := finalizeRolledBackTransfer(ctx, rt, *transferID, releaseLocalFence, cleanupBackup); finErr != nil {
			return fmt.Errorf("complete relay transfer rolled back locally after (%w) but %v", err, finErr)
		}
		return fmt.Errorf("complete relay transfer aborted by Control reconcile (destination cleanly restored): %w", err)
	}
	// R3 New P1: Release the local SQLite fence FIRST (bounded fresh context, checking errors)
	// and ONLY remove the recovery journal AFTER the local fence is cleanly cleared!
	if relErr := releaseLocalFence(); relErr != nil {
		return fmt.Errorf("complete relay transfer succeeded but local fence release failed (journal retained for recovery): %w", relErr)
	}
	cleanupBackup()
	return writeJSON(stdout, map[string]any{
		"imported": imported,
		"transfer": receipt,
	})
}

// finalizeRolledBackTransfer enforces ONE rollback-finalization path (R3 New P1):
// ONLY finalize Control `aborted` (`rollback_completed: true`) and clear the local SQLite
// fence AFTER verifying either no recovery journal was written OR `RollbackCompleted == true`
// has been durably persisted to disk. Any load/marker error keeps BOTH fences + backup intact!
func finalizeRolledBackTransfer(
	ctx context.Context,
	rt *daemonRuntime,
	transferID string,
	releaseLocalFence func() error,
	cleanupBackup func(),
) error {
	jLoaded, loadErr := agentswitch.LoadRelayRecoveryJournal(ctx, rt.store, transferID)
	if loadErr != nil {
		_, _ = rt.client.ReconcileRelayTransfer(ctx, rt.token, transferID, false)
		return fmt.Errorf("load recovery journal %s: %w", transferID, loadErr)
	}
	if jLoaded != nil && !jLoaded.RollbackCompleted {
		_, _ = rt.client.ReconcileRelayTransfer(ctx, rt.token, transferID, false)
		return fmt.Errorf("rollback_completed marker not yet durable for %s", transferID)
	}
	if _, rbErr := rt.client.ReconcileRelayTransfer(ctx, rt.token, transferID, false); rbErr != nil {
		return fmt.Errorf("transition transfer %s to rolling_back: %w", transferID, rbErr)
	}
	finalRec, finalErr := rt.client.ReconcileRelayTransfer(ctx, rt.token, transferID, true)
	if finalErr != nil || finalRec == nil || finalRec.State != "aborted" {
		return fmt.Errorf("confirm Control abort for %s: %v", transferID, finalErr)
	}
	if relErr := releaseLocalFence(); relErr != nil {
		return fmt.Errorf("release local fence after rollback of %s (journal retained): %w", transferID, relErr)
	}
	if cleanupBackup != nil {
		cleanupBackup()
	} else if jLoaded != nil {
		_ = agentswitch.DeleteRelayRecoveryJournal(ctx, rt.store, transferID)
		if jLoaded.BackupDir != "" {
			_ = os.RemoveAll(jLoaded.BackupDir)
		}
	}
	return nil
}
