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
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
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
	aborted          bool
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
	client.RunFence = func(runID string) (string, bool) {
		if c, ok := sink.RunFence(runID); ok {
			return c, true
		}
		return rt.store.CommandReceiptFence(ctx, runID)
	}
	relay.SetRunFenceLookup(client.RunFence)
	relay.SetCommandAcknowledger(client.AckCommand)
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)
	relay.SetSteerSettler(controlSteerSettler(rt, sink))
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
	argv := flags.Args()
	if len(argv) == 0 {
		return errors.New("workroom admit requires an agent command")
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
	// Interactive admit selects an arbitrary queued request before Control
	// reveals its access mode, so reserve the physical worktree for every
	// attempt; a read-only receipt releases the reservation in BindAdmission.
	run, err := rt.execution().Admit(ctx, *workroomID, control.AdmitRequest{
		RequestID: *requestID, TargetAgentProfile: *profile, LocalWorktreeID: identity.WorktreeID,
	})
	if err != nil {
		return err
	}
	// P1-01 & P1-08: Wire a REAL live relay sink & consumer directly into admit (NEVER pass nil!).
	sink := newWorkroomTimelineSink(stdout)
	liveClient, _, stopRelay, relayErr := startWorkroomLiveRelay(ctx, rt, *workroomID, sink)
	if relayErr != nil {
		return run.Close(ctx, relayErr, execution.Terminal{})
	}
	defer stopRelay()

	_, err = executeAdmittedTurn(ctx, rt, run, *worktreePath, *seedPath, "", argv, sink, liveClient, stdout)
	return err
}

// turnExecutionOutcome captures verified evidence from one executed admitted turn
// so `workroom switch` can bind `RecordSwitchResumed` to real native evidence (P2-05).
type turnExecutionOutcome struct {
	TurnID            string
	ObservedSessionID string
	ProcessExitErr    error
}

// executeAdmittedTurn locks the writer checkout or isolates a read-only snapshot,
// then starts the turn on Control. Only the canonical seed returned by that
// StartTurn may reach the child, after an egress check and on-disk digest verification.
// Child output is scrubbed in memory, and writer diff evidence goes to Control over HTTP.
// It closes the Run: whatever fails, the Run ends through internal/execution.
func executeAdmittedTurn(
	ctx context.Context,
	rt *daemonRuntime,
	run *execution.Run,
	worktreePath string,
	localSeedPath string,
	stagingHome string,
	argv []string,
	sink *workroomTimelineSink,
	liveClient *workroom.Client,
	stdout io.Writer,
) (outcome turnExecutionOutcome, retErr error) {
	admitted := run.AdmittedRun
	turnID := "turn-" + newLaunchIncarnationID()
	outcome.TurnID = turnID
	endTransitionID := "end-" + sha256Hex([]byte(admitted.RunID + "|" + turnID))[:32]
	aborted := false
	defer func() {
		state := "failed"
		if aborted || (sink != nil && sink.RunAborted(admitted.RunID)) {
			state = "stopped"
		}
		retErr = run.Close(ctx, retErr, execution.Terminal{State: state, TransitionID: endTransitionID})
	}()

	var identity worktreeid.Identity
	var err error
	if admitted.AccessMode == "writer" {
		identity, err = run.Worktree(ctx)
	} else {
		identity, err = worktreeid.Resolve(ctx, worktreePath)
	}
	if err != nil {
		return outcome, fmt.Errorf("resolve worktree for admitted turn: %w", err)
	}
	if err := verifyAdmittedWorktreeIdentity(ctx, rt, admitted, identity); err != nil {
		return outcome, err
	}
	if sink == nil {
		sink = newWorkroomTimelineSink(stdout)
	}

	beforeSnap, err := agentswitch.GitStatus(ctx, identity.Toplevel)
	if err != nil {
		return outcome, fmt.Errorf("capture before-turn worktree state: %w", err)
	}

	turnDir, err := os.MkdirTemp("", "symmetry-turn-*")
	if err != nil {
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
			return outcome, fmt.Errorf("check authoritative workroom redaction version: %w", cErr)
		} else if ok && cursor.RedactionVersion != admittedRV {
			if cursor.RedactionVersion > admittedRV {
				return outcome, fmt.Errorf("admitted seed redaction_version %d lags authoritative %d (quarantined)", admittedRV, cursor.RedactionVersion)
			}
		}
		qIDs, idErr := rt.store.ListQuarantinedEventIDs(ctx, admitted.WorkroomID)
		if idErr != nil {
			return outcome, fmt.Errorf("list durable quarantine tombstones before seed materialization: %w", idErr)
		}
		if len(qIDs) > 0 && len(admitted.SeedPayload) > 0 {
			if rawCheck, mErr := json.Marshal(admitted.SeedPayload); mErr == nil {
				if qid := workroom.MatchingQuarantinedEventID(rawCheck, qIDs...); qid != "" {
					return outcome, fmt.Errorf("admitted seed payload references quarantined event %q", qid)
				}
			}
		}
		if localSeedPath != "" {
			if quarantined, qErr := rt.store.HasQuarantineTombstoneUpTo(ctx, admitted.WorkroomID, admitted.SeedRoomSeq); qErr != nil {
				return outcome, fmt.Errorf("check durable quarantine tombstones for %q: %w", localSeedPath, qErr)
			} else if quarantined {
				_ = os.Chmod(localSeedPath, 0o600)
				if rmErr := os.Remove(localSeedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return outcome, fmt.Errorf("remove quarantined local seed %q: %w", localSeedPath, rmErr)
				}
				localSeedPath = ""
			}
		}
	}

	// Every command refusal (unknown or untrusted binary, read-only violation,
	// conflicting flags, unseedable CLI) happens here, before StartTurn.
	launch, err := registry.Default().Plan(harness.LaunchRequest{
		Argv:            argv,
		AccessMode:      admitted.AccessMode,
		LiveWorktreeDir: identity.Toplevel,
	})
	if err != nil {
		return outcome, err
	}
	// P1-04: Readonly/reconciliation turns also run inside a detached Goal 0012 shadow-backed
	// read-only snapshot directory (chmod 0500/0400).
	execDir := identity.Toplevel
	var roBeforeDigest string
	if admitted.AccessMode == "readonly" {
		roDir, digest, cleanupRO, roErr := materializeReadOnlySnapshotFromShadow(ctx, identity.Toplevel)
		if roErr != nil {
			return outcome, fmt.Errorf("create isolated read-only snapshot: %w", roErr)
		}
		defer cleanupRO()
		execDir = roDir
		roBeforeDigest = digest
	}

	seedFile := filepath.Join(turnDir, "seed.json")
	seq := admitted.SeedRoomSeq
	startReq := control.StartTurnRequest{
		TurnID:           turnID,
		SteerMode:        string(launch.SteerMode),
		SeedRoomSeq:      &seq,
		RedactionVersion: &admittedRV,

		ClaimID: admitted.ClaimID,
	}
	rawStartBody, mErr := json.Marshal(startReq)
	if mErr != nil {
		return outcome, fmt.Errorf("marshal start turn request: %w", mErr)
	}
	started, startErr := deliverTurn(ctx, rt, admitted, outbox.TurnStart(admitted.RunID, turnID, rawStartBody))
	if startErr != nil {
		return outcome, fmt.Errorf("start admitted turn rejected before child launch: %w", startErr)
	}
	startReceipt := started.StartTurn
	if err := validateStartTurnReceipt(startReceipt, admitted.RunID, turnID, admittedRV); err != nil {
		return outcome, fmt.Errorf("start-turn receipt invalid: %w", err)
	}
	authRaw := []byte(startReceipt.CanonicalSeedJSON)
	if rt.boundary == nil {
		return outcome, errors.New("scrub start-turn canonical seed: egress boundary unavailable")
	}
	_, stats, sErr := rt.boundary.Envelope(authRaw)
	if sErr != nil {
		_, stats, sErr = rt.boundary.StructuredPayload(authRaw)
	}
	if sErr != nil || stats.RedactedCount > 0 || stats.OmittedFields > 0 || stats.WithheldSpans > 0 {
		return outcome, errors.New("start-turn canonical seed failed egress scrubbing")
	}
	if wErr := os.WriteFile(seedFile, authRaw, 0o400); wErr != nil {
		return outcome, wErr
	}
	seedSHA, seedErr := verifySeedFileDigest(seedFile, startReceipt.SeedSHA256)
	if seedErr != nil {
		return outcome, fmt.Errorf("verify start-turn canonical seed: %w", seedErr)
	}
	canonicalSeedBytes := authRaw
	var constructedSeedFile string
	if localSeedPath != "" {
		if rawLocalSeed, readErr := os.ReadFile(localSeedPath); readErr == nil && len(rawLocalSeed) > 0 {
			scrubbedSeed, scrubErr := rt.scrubText(rawLocalSeed)
			if scrubErr != nil {
				return outcome, fmt.Errorf("scrub local switch seed: %w", scrubErr)
			}
			constructedSeedFile = filepath.Join(turnDir, "constructed-seed.md")
			if wErr := os.WriteFile(constructedSeedFile, scrubbedSeed, 0o400); wErr != nil {
				return outcome, wErr
			}
			sink.TrackSeedArtifact(constructedSeedFile, admitted.SeedRoomSeq, nil)
		}
	}
	sink.TrackSeedArtifact(seedFile, admitted.SeedRoomSeq, nil)
	if localSeedPath != "" {
		sink.TrackSeedArtifact(localSeedPath, admitted.SeedRoomSeq, nil)
	}

	// P1-03, P1-04 & P1-11: Bind canonical seed input & read-only sandbox flags directly into
	// the native harness CLI contract. Arbitrary or untrusted binaries report
	// steer_mode="unsupported" & tool evidence="unknown".
	childArgs, err := launch.ChildArgs(execDir, seedFile, canonicalSeedBytes)
	if err != nil {
		return outcome, err
	}

	// One-shot native launches use EOF stdin because stock Codex reads it to EOF before dispatch.
	var inRead io.Reader
	var inWrite *os.File
	if !launch.SeedBound {
		var pipeRead *os.File
		pipeRead, inWrite, err = os.Pipe()
		if err != nil {
			return outcome, fmt.Errorf("create native control stdin pipe: %w", err)
		}
		inRead = pipeRead
	}
	closeStdinPipe := func() {
		if pipeRead, ok := inRead.(*os.File); ok && pipeRead != nil {
			_ = pipeRead.Close()
		}
		if inWrite != nil {
			_ = inWrite.Close()
		}
	}
	defer closeStdinPipe()
	bridge, err := newSupervisedTurnBridge(admitted.RunID, turnID, admitted.WorkroomID, admitted.RunToken, launch, sink, rt, rt.boundary, inWrite)
	if err != nil {
		return outcome, err
	}
	bridge.BindExpectedSeed(admitted.SeedRoomSeq, seedSHA)
	bridge.BindFence(admitted.ClaimID)
	sink.RegisterRunFence(admitted.RunID, admitted.ClaimID)
	sink.RegisterRunToken(admitted.RunID, admitted.RunToken)
	liveEmitter := newLiveWorkroomEmitter(liveClient, admitted.ClaimID)
	defer liveEmitter.Close(liveEmitCloseGrace)
	bridge.SetLiveEmitter(liveEmitter)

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
		extraEnv = append(extraEnv, "SYMMETRY_STAGING_HOME="+stagingHome, "SYMMETRY_RESUME_SESSION=1")
	}
	childEnv := buildScrubbedChildEnv(admitted.AccessMode, identity.Toplevel, execDir, extraEnv)

	var steerDeliver func(context.Context, workroom.Command) error
	if launch.SteerMode == harness.SteerNativeMidTurn {
		steerDeliver = bridge.DeliverSteer
	}

	exit, runErr := run.Supervise(ctx, execution.Process{LeaseEndsAtExit: true, Plan: supervise.Plan{
		Command: supervise.Command{
			Path:   launch.Executable,
			Args:   childArgs,
			Dir:    execDir,
			Env:    childEnv,
			Stdin:  inRead,
			Stream: true,
			Stdout: supervise.SinkFunc(bridge.Drain),
			Stderr: supervise.SinkFunc(bridge.DrainStderr),
		},
		// Close the control stdin write end before the supervisor proves the tree
		// stopped so a child blocked reading stdin sees EOF promptly on stop.
		CloseStdin: func() {
			if inWrite != nil {
				_ = inWrite.Close()
			}
		},
		OnStarted: func(startCtx context.Context, handle *supervise.Handle) error {
			sink.RegisterSessionControlWithSteer(admitted.RunID, turnID, handle.Tree(), steerDeliver)
			if !launch.SeedBound {
				if deliverErr := bridge.DeliverCanonicalSeed(admitted.SeedRoomSeq, seedSHA, canonicalSeedBytes); deliverErr != nil {
					return fmt.Errorf("deliver canonical seed to child stdin: %w", deliverErr)
				}
			}
			if waitSeedErr := bridge.WaitSeedConsumed(startCtx, 5*time.Second); waitSeedErr != nil {
				return waitSeedErr
			}
			bridge.SignalTurnReady()
			return nil
		},
	}, AfterExit: func(supervise.Outcome, error) error {
		aborted = sink.RunAborted(admitted.RunID)
		sink.UnregisterSessionControl(admitted.RunID)
		closeStdinPipe()
		return nil
	}})
	outcome.ProcessExitErr = exit.ExitErr
	if !run.Started() || !exit.Proof.Proven {
		return outcome, runErr
	}
	waitErr := exit.ExitErr
	var afterSnap agentswitch.GitSnapshot
	var snapErr error
	var diffErrMsg string
	if run.Writer() {
		afterSnap, snapErr = exit.Evidence, exit.EvidenceErr
		if releaseErr := run.Release(ctx); releaseErr != nil || runErr != nil {
			return outcome, errors.Join(runErr, releaseErr, snapErr)
		}
		if snapErr != nil && afterSnap.HEAD != "" {
			diffErrMsg, snapErr = snapErr.Error(), nil
		}
	} else {
		if runErr != nil {
			return outcome, runErr
		}
		afterSnap, snapErr = agentswitch.GitStatus(ctx, identity.Toplevel)
	}
	// P1-04: Verify the isolated immutable read-only snapshot directory itself was NOT modified!
	var roViolationErr error
	if admitted.AccessMode == "readonly" {
		if roAfter, hErr := hashTreeReadOnly(execDir); hErr != nil || roAfter != roBeforeDigest {
			roViolationErr = errors.New("readonly boundary violation: isolated read-only snapshot directory mutated")
		}
	}

	if evErr := sink.QuarantineEvictionErr(); evErr != nil {
		return outcome, fmt.Errorf("quarantine artifact eviction failed: %w", evErr)
	}
	if appErr := bridge.ApprovalErrors(); appErr != nil {
		return outcome, fmt.Errorf("native approval registration failed: %w", appErr)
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
	processFailed := waitErr != nil
	// P1-11: When the supervised process exits non-zero / fails OR the provider stream
	// failed/is unobserved, NEVER synthesize or pass through silent `NO_REPLY`!
	if processFailed {
		bridge.MarkStreamFailed()
	}
	terminalState := "succeeded"
	if aborted {
		terminalState = "stopped"
	} else if processFailed || bridge.IsStreamFailed() {
		terminalState = "failed"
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
	silenceIntent := replyBody == "NO_REPLY"
	if processFailed {
		if replyBody == "" || replyBody == "NO_REPLY" {
			replyBody = fmt.Sprintf("Turn process exited with error: %v", waitErr)
		}
	} else if bridge.IsStreamFailed() {
		if replyBody == "" || replyBody == "NO_REPLY" {
			replyBody = "Turn provider stream ended with error"
		}
	} else if replyBody == "" {
		if evidenceStatus != "observed" {
			replyBody = "Turn completed without verified provider stream evidence"
		} else {
			replyBody = "NO_REPLY"
		}
	} else if replyBody == "NO_REPLY" && evidenceStatus != "observed" {
		replyBody = "Turn completed without verified provider stream evidence"
	}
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
		WorkroomID:    admitted.WorkroomID,
		TurnID:        turnID,
		Body:          replyBody,
		SilenceIntent: silenceIntent,
		ClaimID:       admitted.ClaimID,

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

	// P1-R10-01: The outbox routes the ENTIRE turn settlement payload through Goal
	// 0012's structured egress scrubber BEFORE transmitting to Control!
	rawMsgBody, mErr := json.Marshal(msgReq)
	if mErr != nil {
		return outcome, fmt.Errorf("marshal turn reply payload: %w", mErr)
	}
	published, pubErr := deliverTurn(ctx, rt, admitted, outbox.TurnPublish(admitted.RunID, turnID, rawMsgBody))
	if pubErr != nil {
		if isStaleRoomSeqRefusal(pubErr) {
			rawHeldBody, hmErr := json.Marshal(control.HeldDraftRequest{
				WorkroomID: admitted.WorkroomID,
				TurnID:     turnID,
				Body:       replyBody,
				ClaimID:    admitted.ClaimID,

				ObservedNativeSession: outcome.ObservedSessionID,
			})
			if hmErr != nil {
				return outcome, fmt.Errorf("marshal held draft payload: %w", hmErr)
			}
			if _, holdErr := deliverTurn(ctx, rt, admitted, outbox.TurnHold(admitted.RunID, turnID, rawHeldBody)); holdErr != nil {
				return outcome, fmt.Errorf("hold stale reply after %v: %w", pubErr, holdErr)
			}
			if endErr := run.Settle(ctx, execution.Terminal{State: terminalState, TransitionID: endTransitionID}); endErr != nil {
				return outcome, fmt.Errorf("settle admitted turn End: %w", endErr)
			}
			return outcome, writeJSON(stdout, map[string]any{
				"run_id":  admitted.RunID,
				"turn_id": turnID,
				"held":    true,
			})
		}
		return outcome, fmt.Errorf("publish admitted turn reply: %w", pubErr)
	}

	if endErr := run.Settle(ctx, execution.Terminal{State: terminalState, TransitionID: endTransitionID}); endErr != nil {
		return outcome, fmt.Errorf("settle admitted turn End: %w", endErr)
	}
	return outcome, writeJSON(stdout, map[string]any{
		"run_id":        admitted.RunID,
		"turn_id":       turnID,
		"seed_sha256":   seedSHA,
		"silent":        published.RoomMessage.Silent,
		"seq":           published.RoomMessage.Seq,
		"room_seq":      published.RoomMessage.RoomSeq,
		"mutated_files": mutatedFiles,
		"diff_err":      diffErrMsg,
		"exit_err":      errString(waitErr),
	})
}
