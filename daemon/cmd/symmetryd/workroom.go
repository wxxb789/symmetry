package main

import (
	"context"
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

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// runWorkroom exposes the production Workroom relay, admission, switch, diff, and
// snapshot-relay commands on symmetryd (P1-01, P1-03, P1-04, P1-06, P1-08, P1-09, P1-11, P2-05, P2-08, P2-09).
func runWorkroom(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workroom requires a subcommand: relay|admit|switch|diff|stage-relay|import-relay")
	}
	switch args[0] {
	case "relay":
		return runWorkroomRelay(ctx, args[1:], stdout)
	case "admit":
		return runWorkroomAdmit(ctx, args[1:], stdout)
	case "switch":
		return runWorkroomSwitch(ctx, args[1:], stdout)
	case "diff":
		return runWorkroomDiff(ctx, args[1:], stdout)
	case "stage-relay":
		return runWorkroomStageRelay(ctx, args[1:], stdout)
	case "import-relay":
		return runWorkroomImportRelay(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown workroom subcommand %q", args[0])
	}
}

// liveControlConsumer represents one verified live native session receiving
// supervisory commands (`abort`, `steer`, `approve_tool`) in memory (P1-01, P1-08).
type liveControlConsumer struct {
	turnID           string
	tree             *proc.Tree
	ch               chan workroom.Command
	done             chan struct{}
	closed           bool
	steerDeliver     func(ctx context.Context, cmd workroom.Command) error
	pendingApprovals map[string]chan string // approval_request_id -> response channel (P1-08)
	approvalAcks     map[string]chan error  // approval_request_id -> native delivery ack
}

// trackedSeedArtifact binds a materialized local seed file (`seed.json`, `SYMMETRY_SEED.md`)
// to the room sequence range / event IDs it was built from so live quarantine redaction
// immediately purges/invalidates it on disk (P1-06).
type trackedSeedArtifact struct {
	path     string
	maxSeq   int64
	eventIDs map[string]struct{}
}

func runWorkroomRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom relay", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*workroomID) == "" {
		return errors.New("workroom relay requires --workroom")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	sink := newWorkroomTimelineSink(stdout)
	relay := workroom.NewRelay(*workroomID, rt.store, sink)
	if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}

	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}

	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, *workroomID, relay, dial)
	relay.SetTurnOutcomeCommandAcknowledger(client.AckCommandOutcomeForTurn)
	// P1-01: Idle `workroom relay` owns zero live child processes and MUST NOT admit or
	// reject commands targeting runs owned by another live process!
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
	return client.Run(ctx)
}

func runWorkroomAdmit(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom admit", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	profile := flags.String("profile", "", "optional target agent profile filter")
	requestID := flags.String("request", "", "optional execution_request UUID filter")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	seedPath := flags.String("seed-path", "", "optional local switch seed path to materialize into turn")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*workroomID) == "" {
		return errors.New("workroom admit requires --workroom")
	}

	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	launchID := newLaunchIncarnationID()
	receiptID := newLaunchIncarnationID()
	admitted, err := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, control.AdmitRequest{
		RequestID:          *requestID,
		TargetAgentProfile: *profile,
		LaunchID:           launchID,
		ReceiptID:          receiptID,
	})
	if err != nil {
		return err
	}

	argv := flags.Args()
	if len(argv) == 0 {
		return writeJSON(stdout, admitted)
	}

	// P1-01 & P1-08: Wire a REAL live relay sink & consumer directly into admit (NEVER pass nil!).
	sink := newWorkroomTimelineSink(stdout)
	liveClient, _, stopRelay, relayErr := startWorkroomLiveRelay(ctx, rt, *workroomID, sink)
	if relayErr != nil {
		// P1-06: Writer admission already committed on Control! Settle/release this unstarted
		// writer claim immediately with a no-launch stop receipt so it is NEVER stranded!
		if settleErr := settleUnstartedAdmittedWriter(ctx, rt, admitted, *worktreePath, launchID, receiptID); settleErr != nil {
			return errors.Join(relayErr, settleErr)
		}
		return relayErr
	}
	defer stopRelay()

	_, err = executeAdmittedTurn(ctx, rt, admitted, *worktreePath, *seedPath, "", launchID, argv, sink, liveClient, stdout)
	return err
}

// settleUnstartedAdmittedWriter releases a writer claim whose Control admission committed
// but whose live relay join failed BEFORE any child process was launched (P1-06).
func settleUnstartedAdmittedWriter(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	worktreePath, launchID, receiptID string,
) error {
	if admitted == nil || admitted.AccessMode != "writer" {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()
	wtID := strings.TrimSpace(admitted.LocalWorktreeID)
	wtToplevel := ""
	if wtID == "" {
		if id, err := worktreeid.Resolve(cleanupCtx, worktreePath); err == nil {
			wtID = id.WorktreeID
			wtToplevel = id.Toplevel
		}
	}
	if wtID == "" {
		return errors.New("settle unstarted writer claim: worktree identity unavailable")
	}
	if launchID == "" {
		launchID = admitted.LaunchID
	}
	if receiptID == "" {
		receiptID = admitted.ReceiptID
	}
	if receiptID == "" {
		receiptID = "rcpt-" + launchID
	}
	ownerSessionID := admitted.OwnerSessionID
	if ownerSessionID == "" {
		ownerSessionID = "session-" + admitted.RunID
	}
	mech := stopMechanism()
	if mech == "" {
		return errors.New("settle unstarted writer claim: stop mechanism unavailable")
	}
	rec := state.WorktreeRelease{
		WorktreeID:      wtID,
		OwnerRunID:      admitted.RunID,
		OwnerSessionID:  ownerSessionID,
		LaunchID:        launchID,
		ReceiptID:       receiptID,
		ClaimID:         admitted.ClaimID,
		Generation:      admitted.Generation,
		RuntimeEpoch:    admitted.RuntimeEpoch,
		OSMechanism:     mech,
		Pid:             0,
		ProvenAt:        utcNow(),
		EvidencePending: false,
		TaskID:          admitted.TaskID,
		WorktreePath:    wtToplevel,
	}
	if err := rt.store.RecordWorktreeRelease(cleanupCtx, rec); err != nil {
		return fmt.Errorf("journal no-launch stop receipt after join failure: %w", err)
	}
	if _, err := releaseWriter(cleanupCtx, rt, wtID, admitted.RunID, ownerSessionID); err != nil {
		return fmt.Errorf("release unstarted writer claim after join failure: %w", err)
	}
	return nil
}

// turnExecutionOutcome captures verified evidence from one executed admitted turn
// so `workroom switch` can bind `RecordSwitchResumed` to real native evidence (P2-05).
type turnExecutionOutcome struct {
	TurnID            string
	ObservedSessionID string
	ProcessExitErr    error
}

// executeAdmittedTurn runs an admitted Workroom turn through Goal 0012's supervised
// process tree (`proc.StartTree`) with:
//   - Local physical writer lock acquisition bound to Control's atomic writer admission (P1-01),
//   - Isolated read-only snapshot checkout for readonly/reconciliation turns so mutations
//     can NEVER touch the live writer worktree (P1-04),
//   - Materialized scrubbed seed written & verified BEFORE StartTurn registers the cut (P1-03),
//   - Streaming pre-emission scrubbing (NO raw stdout.log written to disk!) (P1-06),
//   - Real content-digest before/after worktree evidence + scrubbed native tool receipts (P1-11),
//   - Live scrubbed Diff projection pushed to `PUT /api/v2/tasks/:task_id/diff` (P2-08/P2-09).
func executeAdmittedTurn(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	worktreePath string,
	localSeedPath string,
	stagingHome string,
	launchID string,
	argv []string,
	sink *workroomTimelineSink,
	liveClient *workroom.Client,
	stdout io.Writer,
) (turnExecutionOutcome, error) {
	var outcome turnExecutionOutcome
	identity, err := worktreeid.Resolve(ctx, worktreePath)
	if err != nil {
		return outcome, fmt.Errorf("resolve worktree for admitted turn: %w", err)
	}

	// P1-01: Verify resolved `--path` physical WorktreeID matches Control's admitted worktree
	// BEFORE acquiring the local writer lock or starting ANY child process!
	if err := verifyAdmittedWorktreeIdentity(ctx, rt, admitted, identity); err != nil {
		return outcome, err
	}

	turnID := "turn-" + newLaunchIncarnationID()
	outcome.TurnID = turnID
	if launchID == "" {
		launchID = admitted.LaunchID
	}
	if launchID == "" {
		launchID = newLaunchIncarnationID()
	}
	receiptID := admitted.ReceiptID
	if receiptID == "" {
		receiptID = newLaunchIncarnationID()
	}
	ownerSessionID := admitted.OwnerSessionID
	if ownerSessionID == "" {
		if s, ok := admitted.SeedPayload["seeded_target_session_id"].(string); ok && s != "" {
			ownerSessionID = s
		}
	}
	if ownerSessionID == "" {
		ownerSessionID = "session-" + admitted.RunID
	}
	if sink == nil {
		sink = newWorkroomTimelineSink(stdout)
	}

	// P1-01: Writer turns acquire the local physical writer lock in SQLite bound to Control's
	// atomically admitted `(run_id, owner_session_id, launch_id, claim_id, generation, runtime_epoch)`
	// using Goal 0012's incarnation-aware writer lock BEFORE launching!
	if admitted.AccessMode == "writer" {
		if err := rt.store.AcquireWorktreeLock(ctx, state.WorktreeLock{
			WorktreeID:     identity.WorktreeID,
			OwnerRunID:     admitted.RunID,
			OwnerSessionID: ownerSessionID,
			LaunchID:       launchID,
			ClaimID:        admitted.ClaimID,
			Generation:     admitted.Generation,
			RuntimeEpoch:   admitted.RuntimeEpoch,
			LaunchState:    state.LaunchStateStarted,
			State:          "writer",
		}); err != nil {
			if errors.Is(err, state.ErrWorktreeClaimed) || errors.Is(err, state.ErrLaunchAlreadyActive) {
				return outcome, agentswitch.ErrWorktreeBusy
			}
			return outcome, fmt.Errorf("acquire local writer lock: %w", err)
		}
	}

	// P1-09: Only journal a proven stop release on startup failure when the process was
	// NEVER started OR `tree.Stop` + `proveStoppedTree` actually succeeded!
	// P1-01: When `startedTree != nil` (`proc.StartTree` already ran), journal the stop proof
	// with `EvidencePending: true` FIRST, capture final GitStatus + Diff projection, and ONLY
	// flip `ready_for_release = 1` + release writer after final capture succeeds!
	releaseWriterOnStartupAbort := func(startedTree *proc.Tree) error {
		if admitted.AccessMode != "writer" {
			return nil
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancel()
		var mech string
		var pid int
		if startedTree != nil {
			if stopErr := startedTree.Stop(cleanupCtx, launchStopGrace); stopErr != nil {
				return fmt.Errorf("stop launched child after startup failure (refusing unproven release): %w", stopErr)
			}
			m, pErr := proveStoppedTree(cleanupCtx, startedTree)
			if pErr != nil {
				return fmt.Errorf("prove child stopped after startup failure (refusing unproven release): %w", pErr)
			}
			mech = m
			pid = startedTree.Pid()
		} else {
			mech = stopMechanism()
		}
		if mech != "" {
			rec := state.WorktreeRelease{
				WorktreeID:      identity.WorktreeID,
				OwnerRunID:      admitted.RunID,
				OwnerSessionID:  ownerSessionID,
				LaunchID:        launchID,
				ReceiptID:       receiptID,
				ClaimID:         admitted.ClaimID,
				Generation:      admitted.Generation,
				RuntimeEpoch:    admitted.RuntimeEpoch,
				OSMechanism:     mech,
				Pid:             pid,
				ProvenAt:        utcNow(),
				EvidencePending: startedTree != nil,
				TaskID:          admitted.TaskID,
				WorktreePath:    identity.Toplevel,
			}
			if err := rt.store.RecordWorktreeRelease(cleanupCtx, rec); err != nil {
				return err
			}
			if startedTree != nil {
				if _, err := reconcilePendingWorktreeEvidence(cleanupCtx, rt, &rec); err != nil {
					return err
				}
			}
			_, _ = releaseWriter(cleanupCtx, rt, identity.WorktreeID, admitted.RunID, ownerSessionID)
		}
		return nil
	}

	// Capture before-turn content-sensitive worktree snapshot (P1-11).
	beforeSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("capture before-turn worktree state: %w", err)
	}

	// Prepare ephemeral turn dir (removed immediately after turn settles; no raw stdout.log ever written!).
	turnDir, err := os.MkdirTemp("", "symmetry-turn-*")
	if err != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, err
	}
	defer os.RemoveAll(turnDir)

	// P1-06: Check BOTH `admitted.SeedPayload` AND `localSeedPath` against the durable SQLite
	// quarantine tombstone table AND authoritative `redaction_version` BEFORE materializing/consuming!
	admittedRV := admitted.RedactionVersion
	if seedRV, hasRV := seedPayloadRedactionVersion(admitted.SeedPayload); hasRV && seedRV > admittedRV {
		admittedRV = seedRV
	}
	if admitted.WorkroomID != "" {
		if cursor, ok, cErr := rt.store.WorkroomCursor(ctx, admitted.WorkroomID); cErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, fmt.Errorf("check authoritative workroom redaction version: %w", cErr)
		} else if ok && cursor.RedactionVersion != admittedRV {
			if cursor.RedactionVersion > admittedRV {
				_ = releaseWriterOnStartupAbort(nil)
				return outcome, fmt.Errorf("admitted seed redaction_version %d lags authoritative %d (quarantined)", admittedRV, cursor.RedactionVersion)
			}
		}
		qIDs, idErr := rt.store.ListQuarantinedEventIDs(ctx, admitted.WorkroomID)
		if idErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, fmt.Errorf("list durable quarantine tombstones before seed materialization: %w", idErr)
		}
		if len(qIDs) > 0 && len(admitted.SeedPayload) > 0 {
			if rawCheck, mErr := json.Marshal(admitted.SeedPayload); mErr == nil {
				sRaw := string(rawCheck)
				for _, qid := range qIDs {
					if qid != "" && strings.Contains(sRaw, qid) {
						_ = releaseWriterOnStartupAbort(nil)
						return outcome, fmt.Errorf("admitted seed payload references quarantined event %q", qid)
					}
				}
			}
		}
		if localSeedPath != "" {
			if quarantined, qErr := rt.store.HasQuarantineTombstoneUpTo(ctx, admitted.WorkroomID, admitted.SeedRoomSeq); qErr != nil {
				_ = releaseWriterOnStartupAbort(nil)
				return outcome, fmt.Errorf("check durable quarantine tombstones for %q: %w", localSeedPath, qErr)
			} else if quarantined {
				_ = os.Chmod(localSeedPath, 0o600)
				if rmErr := os.Remove(localSeedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					_ = releaseWriterOnStartupAbort(nil)
					return outcome, fmt.Errorf("remove quarantined local seed %q: %w", localSeedPath, rmErr)
				}
				localSeedPath = ""
			}
		}
	}

	// P1-03: Write ONE canonical authoritative `seed.json` directly from Control's
	// `CanonicalSeedJSON` (verbatim bytes matching Control's `seed_sha256`!) when supplied,
	// ALWAYS routing it through the enrolled daemon scrubber BEFORE writing to disk or
	// passing to the child (P1-06)! Inspect `ScrubStats` directly (instead of comparing
	// Go `json.Marshal` HTML-escaped bytes against Control's RFC 8785 JSON) so benign `<`, `>`, `&`
	// markup never triggers a false positive while any redacted/omitted/withheld secret fails closed!
	var canonicalSeedBytes []byte
	expectedSeedSHA := admitted.SeedSHA256
	if admitted.CanonicalSeedJSON != "" {
		rawCanonical := []byte(admitted.CanonicalSeedJSON)
		if rt.boundary == nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, errors.New("scrub canonical turn seed payload: egress boundary unavailable")
		}
		_, stats, sErr := rt.boundary.Envelope(rawCanonical)
		if sErr != nil {
			_, stats, sErr = rt.boundary.StructuredPayload(rawCanonical)
			if sErr != nil {
				_ = releaseWriterOnStartupAbort(nil)
				return outcome, fmt.Errorf("scrub canonical turn seed payload: %w", sErr)
			}
		}
		if stats.RedactedCount > 0 || stats.OmittedFields > 0 || stats.WithheldSpans > 0 {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, errors.New("canonical turn seed contained unscrubbed secret material; refusing to consume tainted seed cut")
		}
		canonicalSeedBytes = rawCanonical
	} else {
		rawSeedBytes, mErr := json.Marshal(admitted.SeedPayload)
		if mErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, mErr
		}
		scrubbedSeedBytes, sErr := rt.scrubStructured(rawSeedBytes)
		if sErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, fmt.Errorf("scrub turn seed payload: %w", sErr)
		}
		canonicalSeedBytes = scrubbedSeedBytes
	}
	seedFile := filepath.Join(turnDir, "seed.json")
	if err := os.WriteFile(seedFile, canonicalSeedBytes, 0o400); err != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, err
	}
	seedReceipt, seedSHA, seedErr := verifyMaterializedSeedReceipt(seedFile, admitted.RunID, turnID, admitted.SeedRoomSeq, expectedSeedSHA)
	if seedErr != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("verify canonical materialized seed before launch: %w", seedErr)
	}
	var constructedSeedFile string
	if localSeedPath != "" {
		if rawLocalSeed, readErr := os.ReadFile(localSeedPath); readErr == nil && len(rawLocalSeed) > 0 {
			scrubbedSeed, scrubErr := rt.scrubText(rawLocalSeed)
			if scrubErr != nil {
				_ = releaseWriterOnStartupAbort(nil)
				return outcome, fmt.Errorf("scrub local switch seed: %w", scrubErr)
			}
			constructedSeedFile = filepath.Join(turnDir, "constructed-seed.md")
			if wErr := os.WriteFile(constructedSeedFile, scrubbedSeed, 0o400); wErr != nil {
				_ = releaseWriterOnStartupAbort(nil)
				return outcome, wErr
			}
			sink.TrackSeedArtifact(constructedSeedFile, admitted.SeedRoomSeq, nil)
		}
	}
	sink.TrackSeedArtifact(seedFile, admitted.SeedRoomSeq, nil)
	if localSeedPath != "" {
		sink.TrackSeedArtifact(localSeedPath, admitted.SeedRoomSeq, nil)
	}

	// P1-04: Enforce real read-only isolation for readonly/reconciliation turns by running the
	// child inside a detached Goal 0012 shadow-backed read-only snapshot directory (chmod 0500/0400)
	// AND requiring a known native harness invoked with documented read-only sandbox flags!
	execDir := identity.Toplevel
	var roBeforeDigest string
	if admitted.AccessMode == "readonly" {
		if err := enforceReadOnlyArgv(argv, identity.Toplevel); err != nil {
			return outcome, err
		}
		roDir, digest, cleanupRO, roErr := materializeReadOnlySnapshotFromShadow(ctx, identity.Toplevel)
		if roErr != nil {
			return outcome, fmt.Errorf("create isolated read-only snapshot: %w", roErr)
		}
		defer cleanupRO()
		execDir = roDir
		roBeforeDigest = digest
	}

	// P1-06: Commit irreversible pre-launch dispatch authorization directly against Control's
	// `EventLog.redact!/4` lock (`StartTurn` with `DispatchOnly: true`) BEFORE preparing argv,
	// launching `proc.StartTree`, or writing seed bytes to child argv/stdin!
	// Control atomically transitions the run/request to `dispatched` (recording
	// `dispatched_redaction_version`) and returns the authoritative canonical seed directly
	// from that dispatch-authorized response — zero second stale pull after authorization!
	seq := seedReceipt.SeedRoomSeq
	_, _, _, _, _, preSteerMode, prePrepErr := prepareNativeHarnessInvocation(argv, admitted.AccessMode, identity.Toplevel, execDir, seedFile, canonicalSeedBytes)
	if prePrepErr != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, prePrepErr
	}
	dispatchReq := control.StartTurnRequest{
		TurnID:           turnID,
		SteerMode:        preSteerMode,
		SeedRoomSeq:      &seq,
		SeedReceipt:      seedReceipt,
		RedactionVersion: &admittedRV,
		DispatchOnly:     true,
		RuntimeEpoch:     admitted.RuntimeEpoch,
		ClaimID:          admitted.ClaimID,
		Generation:       admitted.Generation,
	}
	dispatchReceipt, dispatchErr := rt.client.StartTurnWithReceipt(ctx, admitted.RunToken, admitted.RunID, dispatchReq)
	if dispatchErr != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("pre-launch dispatch authorization rejected before child launch: %w", dispatchErr)
	}
	if dispatchReceipt != nil && dispatchReceipt.CanonicalSeedJSON != "" {
		authRaw := []byte(dispatchReceipt.CanonicalSeedJSON)
		if rt.boundary == nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, errors.New("scrub dispatch-authorized canonical seed: egress boundary unavailable")
		}
		_, stats, sErr := rt.boundary.Envelope(authRaw)
		if sErr != nil {
			_, stats, sErr = rt.boundary.StructuredPayload(authRaw)
		}
		if sErr != nil || stats.RedactedCount > 0 || stats.OmittedFields > 0 || stats.WithheldSpans > 0 {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, errors.New("dispatch-authorized canonical seed failed egress scrubbing")
		}
		_ = os.Chmod(seedFile, 0o600)
		if wErr := os.WriteFile(seedFile, authRaw, 0o400); wErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, wErr
		}
		expectedAuthSHA := dispatchReceipt.SeedSHA256
		if expectedAuthSHA == "" {
			expectedAuthSHA = expectedSeedSHA
		}
		var authErr error
		seedReceipt, seedSHA, authErr = verifyMaterializedSeedReceipt(seedFile, admitted.RunID, turnID, admitted.SeedRoomSeq, expectedAuthSHA)
		if authErr != nil {
			_ = releaseWriterOnStartupAbort(nil)
			return outcome, fmt.Errorf("verify dispatch-authorized canonical seed: %w", authErr)
		}
		canonicalSeedBytes = authRaw
	}

	// P1-03, P1-04 & P1-11: Bind canonical seed input & read-only sandbox flags directly into
	// the native harness CLI contract, and distinguish known native harness adapters from
	// arbitrary untrusted binaries (which report steer_mode="unsupported" & tool evidence="unknown").
	resolvedExe, childArgs, detectedAdapter, trustedProvider, nativeSeedBound, steerMode, prepErr := prepareNativeHarnessInvocation(argv, admitted.AccessMode, identity.Toplevel, execDir, seedFile, canonicalSeedBytes)
	if prepErr != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, prepErr
	}
	knownAdapter := detectedAdapter != ""
	expectedAdapter := admitted.TargetAgentProfile
	if detectedAdapter != "" {
		expectedAdapter = detectedAdapter
	}

	// P1-06 & P1-11: Separate child stdout and stderr cleanly via distinct pipes so untrusted
	// stderr can NEVER inject adapter protocol frames, streaming both through Goal 0012's scrubber!
	inRead, inWrite, err := os.Pipe()
	if err != nil {
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("create native control stdin pipe: %w", err)
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		_ = inRead.Close()
		_ = inWrite.Close()
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("create scrubbed output pipe: %w", err)
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		_ = inRead.Close()
		_ = inWrite.Close()
		_ = outRead.Close()
		_ = outWrite.Close()
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("create scrubbed stderr pipe: %w", err)
	}
	bridge, err := newSupervisedTurnBridge(admitted.RunID, turnID, admitted.WorkroomID, admitted.RunToken, expectedAdapter, knownAdapter, trustedProvider, nativeSeedBound, sink, rt, rt.boundary, inWrite)
	if err != nil {
		_ = inRead.Close()
		_ = inWrite.Close()
		_ = outRead.Close()
		_ = outWrite.Close()
		_ = errRead.Close()
		_ = errWrite.Close()
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, err
	}
	bridge.BindExpectedSeed(admitted.SeedRoomSeq, seedSHA)
	drainDone := make(chan error, 1)
	go func() {
		defer outRead.Close()
		drainDone <- bridge.Drain(ctx, outRead)
	}()
	stderrDone := make(chan error, 1)
	go func() {
		defer errRead.Close()
		stderrDone <- bridge.DrainStderr(ctx, errRead)
	}()

	extraEnv := []string{
		"SYMMETRY_RUN_ID=" + admitted.RunID,
		"SYMMETRY_TURN_ID=" + turnID,
		"SYMMETRY_WORKROOM_ID=" + admitted.WorkroomID,
		"SYMMETRY_ACCESS_MODE=" + admitted.AccessMode,
		"SYMMETRY_SEED_FILE=" + seedFile,
		"SYMMETRY_SEED_SHA256=" + seedSHA,
		"SYMMETRY_SEED_ROOM_SEQ=" + fmt.Sprintf("%d", admitted.SeedRoomSeq),
	}
	if constructedSeedFile != "" {
		extraEnv = append(extraEnv, "SYMMETRY_CONSTRUCTED_SEED_FILE="+constructedSeedFile)
	}
	if seededSession, ok := admitted.SeedPayload["seeded_target_session_id"].(string); ok && seededSession != "" {
		extraEnv = append(extraEnv, "SYMMETRY_SEEDED_SESSION="+seededSession)
	}
	if stagingHome != "" {
		// P2-05: Wire converted session staging home directly into replacement writer B!
		extraEnv = append(extraEnv, "SYMMETRY_STAGING_HOME="+stagingHome, "SYMMETRY_RESUME_SESSION=1")
	}
	childEnv := buildScrubbedChildEnv(admitted.AccessMode, identity.Toplevel, execDir, extraEnv)

	_ = liveClient

	// Start the supervised child process tree with the materialized seed file and separate stdout/stderr pipes.
	tree, err := proc.StartTree(proc.Spec{
		Path:   resolvedExe,
		Args:   childArgs,
		Dir:    execDir,
		Env:    childEnv,
		Stdin:  inRead,
		Stdout: outWrite,
		Stderr: errWrite,
	})
	// Close parent's write end of the pipe immediately after child inherits it so
	// bridge.Drain(outRead) sees EOF as soon as the supervised tree exits!
	_ = inRead.Close()
	_ = outWrite.Close()
	_ = errWrite.Close()
	if err != nil {
		_ = inWrite.Close()
		<-drainDone
		<-stderrDone
		_ = releaseWriterOnStartupAbort(nil)
		return outcome, fmt.Errorf("start admitted workroom turn: %w", err)
	}
	defer inWrite.Close()

	sink.RegisterSessionControlWithSteer(admitted.RunID, turnID, tree, bridge.DeliverSteer)
	defer sink.UnregisterSessionControl(admitted.RunID)

	// P1-03: Deliver the verified canonical seed bytes over stdin when not bound via native CLI
	// argv, AND require verifiable consumption / provider-native acceptance (`WaitSeedConsumed`)
	// on EVERY route (including `nativeSeedBound == true`!) BEFORE advancing `observed_room_seq`
	// on Control via StartTurn!
	if !nativeSeedBound {
		if deliverErr := bridge.DeliverCanonicalSeed(admitted.SeedRoomSeq, seedSHA, canonicalSeedBytes); deliverErr != nil {
			abortErr := releaseWriterOnStartupAbort(tree)
			_ = inWrite.Close()
			<-drainDone
			<-stderrDone
			if abortErr != nil {
				return outcome, fmt.Errorf("deliver canonical seed (%v) and stop child: %w", deliverErr, abortErr)
			}
			return outcome, fmt.Errorf("deliver canonical seed to child stdin: %w", deliverErr)
		}
	}
	if waitSeedErr := bridge.WaitSeedConsumed(ctx, 5*time.Second); waitSeedErr != nil {
		abortErr := releaseWriterOnStartupAbort(tree)
		_ = inWrite.Close()
		<-drainDone
		<-stderrDone
		if abortErr != nil {
			return outcome, fmt.Errorf("verify canonical seed consumption (%v) and stop child: %w", waitSeedErr, abortErr)
		}
		return outcome, waitSeedErr
	}

	// P1-03 & P1-06: Submit StartTurn with the admitted cut's redaction_version (verified
	// against Control's CURRENT redaction_version) and daemon-verified seed_receipt.
	// Only unblock pending approval prompt registrations AFTER StartTurn commits active_turn_id!
	startReq := control.StartTurnRequest{
		TurnID:           turnID,
		SteerMode:        steerMode,
		SeedRoomSeq:      &seq,
		SeedReceipt:      seedReceipt,
		RedactionVersion: &admittedRV,
		RuntimeEpoch:     admitted.RuntimeEpoch,
		ClaimID:          admitted.ClaimID,
		Generation:       admitted.Generation,
	}
	if err := rt.client.StartTurn(ctx, admitted.RunToken, admitted.RunID, startReq); err != nil {
		abortErr := releaseWriterOnStartupAbort(tree)
		_ = inWrite.Close()
		<-drainDone
		<-stderrDone
		if abortErr != nil {
			return outcome, fmt.Errorf("start admitted turn (%v) and stop child: %w", err, abortErr)
		}
		return outcome, fmt.Errorf("start admitted turn: %w", err)
	}
	// P1-08: Unblock any buffered/in-flight approval_request prompts now that Control has
	// active_turn_id committed AND the live session consumer is registered!
	bridge.SignalTurnReady()

	waitErr := tree.Wait()
	outcome.ProcessExitErr = waitErr
	mechanism, stopErr := proveStoppedTree(ctx, tree)
	if stopErr != nil {
		_ = inWrite.Close()
		<-drainDone
		<-stderrDone
		return outcome, fmt.Errorf("prove admitted turn stopped: %w", stopErr)
	}

	// P1-01: Step 1 — Journal the observed OS stop proof IMMEDIATELY after the process exits
	// with `EvidencePending: true` (`ready_for_release = 0`), then execute final GitStatus +
	// fenced Diff PUT + `MarkWorktreeReleaseEvidenceReady` + release strictly through the
	// single serialized OS-locked owner (`reconcilePendingWorktreeEvidence`)!
	var afterSnap agentswitch.GitSnapshot
	var snapErr error
	var diffErrMsg string
	if admitted.AccessMode == "writer" {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
		defer cancelCleanup()
		rec := state.WorktreeRelease{
			WorktreeID:      identity.WorktreeID,
			OwnerRunID:      admitted.RunID,
			OwnerSessionID:  ownerSessionID,
			LaunchID:        launchID,
			ReceiptID:       receiptID,
			ClaimID:         admitted.ClaimID,
			Generation:      admitted.Generation,
			RuntimeEpoch:    admitted.RuntimeEpoch,
			OSMechanism:     mechanism,
			Pid:             tree.Pid(),
			ProvenAt:        utcNow(),
			EvidencePending: true,
			TaskID:          admitted.TaskID,
			WorktreePath:    identity.Toplevel,
		}
		if relErr := rt.store.RecordWorktreeRelease(cleanupCtx, rec); relErr != nil {
			_ = inWrite.Close()
			<-drainDone
			<-stderrDone
			return outcome, fmt.Errorf("journal durable writer stop proof: %w", relErr)
		}
		recSnap, recErr := reconcilePendingWorktreeEvidence(cleanupCtx, rt, &rec)
		if recErr != nil {
			if recSnap.HEAD != "" {
				afterSnap = recSnap
				diffErrMsg = recErr.Error()
			} else {
				snapErr = recErr
			}
		} else {
			afterSnap = recSnap
			if _, relErr := releaseWriter(cleanupCtx, rt, identity.WorktreeID, admitted.RunID, ownerSessionID); relErr != nil {
				var apiErr *control.APIError
				if !errors.As(relErr, &apiErr) || apiErr.Status != http.StatusConflict {
					_ = inWrite.Close()
					<-drainDone
					<-stderrDone
					return outcome, fmt.Errorf("release writer claim after stop proof (journaled for replay): %w", relErr)
				}
			}
		}
	} else {
		// P1-01: Readonly turns NEVER push authoritative worktree Diff projections!
		// Only the writer holding the exclusive per-worktree evidence lock publishes Diff.
		afterSnap, snapErr = agentswitch.GitStatus(ctx, identity.Toplevel)
	}

	// P1-04: Verify the isolated immutable read-only snapshot directory itself was NOT modified!
	var roViolationErr error
	if admitted.AccessMode == "readonly" {
		if roAfter, hErr := hashTreeReadOnly(execDir); hErr != nil || roAfter != roBeforeDigest {
			roViolationErr = errors.New("readonly boundary violation: isolated read-only snapshot directory mutated")
		}
	}

	_ = inWrite.Close()
	drainErr := <-drainDone
	stderrErr := <-stderrDone
	if evErr := sink.QuarantineEvictionErr(); evErr != nil {
		return outcome, fmt.Errorf("quarantine artifact eviction failed: %w", evErr)
	}
	if appErr := bridge.ApprovalErrors(); appErr != nil {
		return outcome, fmt.Errorf("native approval registration failed: %w", appErr)
	}
	if drainErr != nil {
		return outcome, fmt.Errorf("drain scrubbed turn output pipe: %w", drainErr)
	}
	if stderrErr != nil {
		return outcome, fmt.Errorf("drain scrubbed turn stderr pipe: %w", stderrErr)
	}
	if snapErr != nil {
		return outcome, fmt.Errorf("capture after-turn worktree state: %w", snapErr)
	}
	if roViolationErr != nil {
		return outcome, roViolationErr
	}

	scrubbedOutput, err := bridge.FinishOutput()
	if err != nil {
		return outcome, fmt.Errorf("finish scrubbing turn output: %w", err)
	}
	replyBody := strings.TrimSpace(string(scrubbedOutput))
	if replyBody == "" {
		replyBody = "NO_REPLY"
	}

	mutatedFiles := 0
	if afterSnap.ContentSHA256 != beforeSnap.ContentSHA256 || afterSnap.StatusSHA256 != beforeSnap.StatusSHA256 || afterSnap.HEAD != beforeSnap.HEAD {
		mutatedFiles = afterSnap.Dirty
		if mutatedFiles == 0 {
			mutatedFiles = 1
		}
	}

	// P1-11: Capture mutating-tool evidence strictly from the daemon's own supervised adapter
	// stream parser — NEVER trusting a child-writable JSON file to self-report `[]`!
	mutatingTools, evidenceStatus := bridge.ObservedToolEvidence()
	outcome.ObservedSessionID = bridge.ObservedNativeSessionID()
	if outcome.ObservedSessionID != "" && !isValidObservedNativeSessionID(outcome.ObservedSessionID) {
		outcome.ObservedSessionID = ""
	}
	// P1-R10-01: Scrub ObservedNativeSession through Goal 0012's egress boundary as well;
	// if the scrubber redacts or rejects it, NEVER derive resume evidence from it!
	if outcome.ObservedSessionID != "" && rt.boundary != nil {
		cleanedSess, sessStats, sErr := rt.boundary.Text([]byte(outcome.ObservedSessionID))
		if sErr != nil || sessStats.RedactedCount > 0 || sessStats.OmittedFields > 0 || sessStats.WithheldSpans > 0 ||
			string(cleanedSess) != outcome.ObservedSessionID {
			outcome.ObservedSessionID = ""
		}
	}

	msgReq := control.RoomMessageRequest{
		WorkroomID:             admitted.WorkroomID,
		TurnID:                 turnID,
		Body:                   replyBody,
		ClaimID:                admitted.ClaimID,
		Generation:             admitted.Generation,
		BeforeHead:             beforeSnap.HEAD,
		AfterHead:              afterSnap.HEAD,
		BeforeStatusSHA256:     beforeSnap.StatusSHA256,
		AfterStatusSHA256:      afterSnap.StatusSHA256,
		BeforeContentSHA256:    beforeSnap.ContentSHA256,
		AfterContentSHA256:     afterSnap.ContentSHA256,
		MutatedFiles:           mutatedFiles,
		MutatingTools:          mutatingTools,
		MutationEvidenceStatus: evidenceStatus,
		ObservedNativeSession:  outcome.ObservedSessionID,
	}

	// P1-R10-01: Route the ENTIRE turn settlement payload through Goal 0012's structured
	// egress scrubber BEFORE transmitting to Control!
	rawMsgBody, mErr := json.Marshal(msgReq)
	if mErr != nil {
		return outcome, fmt.Errorf("marshal turn reply payload: %w", mErr)
	}
	scrubbedMsgBody, sErr := rt.scrubStructured(rawMsgBody)
	if sErr != nil {
		return outcome, fmt.Errorf("scrub turn reply payload: %w", sErr)
	}
	ack, pubErr := rt.client.PublishRoomMessageBody(ctx, admitted.RunToken, admitted.RunID, scrubbedMsgBody)
	if pubErr != nil {
		var apiErr *control.APIError
		if errors.As(pubErr, &apiErr) && apiErr.Status == http.StatusConflict && strings.HasPrefix(apiErr.Code, "stale_room_seq") {
			rawHeldBody, hmErr := json.Marshal(control.HeldDraftRequest{
				WorkroomID:            admitted.WorkroomID,
				TurnID:                turnID,
				Body:                  replyBody,
				ClaimID:               admitted.ClaimID,
				Generation:            admitted.Generation,
				ObservedNativeSession: outcome.ObservedSessionID,
			})
			if hmErr != nil {
				return outcome, fmt.Errorf("marshal held draft payload: %w", hmErr)
			}
			scrubbedHeldBody, hsErr := rt.scrubStructured(rawHeldBody)
			if hsErr != nil {
				return outcome, fmt.Errorf("scrub held draft payload: %w", hsErr)
			}
			if holdErr := rt.client.HoldStaleReplyBody(ctx, admitted.RunToken, admitted.RunID, scrubbedHeldBody); holdErr != nil {
				return outcome, fmt.Errorf("hold stale reply after %v: %w", pubErr, holdErr)
			}
			return outcome, writeJSON(stdout, map[string]any{
				"run_id":  admitted.RunID,
				"turn_id": turnID,
				"held":    true,
			})
		}
		return outcome, fmt.Errorf("publish admitted turn reply: %w", pubErr)
	}

	return outcome, writeJSON(stdout, map[string]any{
		"run_id":        admitted.RunID,
		"turn_id":       turnID,
		"seed_sha256":   seedSHA,
		"silent":        ack.Silent,
		"seq":           ack.Seq,
		"room_seq":      ack.RoomSeq,
		"mutated_files": mutatedFiles,
		"diff_err":      diffErrMsg,
		"exit_err":      errString(waitErr),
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
