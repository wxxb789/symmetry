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

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// runWorkroom exposes the production Workroom relay, admission, switch, and
// snapshot-relay commands on symmetryd (P1-01, P1-09, P2-09).
func runWorkroom(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("workroom requires a subcommand: relay|admit|switch|stage-relay")
	}
	switch args[0] {
	case "relay":
		return runWorkroomRelay(ctx, args[1:], stdout)
	case "admit":
		return runWorkroomAdmit(ctx, args[1:], stdout)
	case "switch":
		return runWorkroomSwitch(ctx, args[1:], stdout)
	case "stage-relay":
		return runWorkroomStageRelay(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown workroom subcommand %q", args[0])
	}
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

	relay := workroom.NewRelay(*workroomID, rt.store, nil)
	if cursor, ok, err := rt.store.WorkroomCursor(ctx, *workroomID); err == nil && ok {
		relay.Restore(cursor.AfterSeq, cursor.RedactionVersion)
	}

	dial := func(dialCtx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
		return ws.Dial(dialCtx, rawURL, protocols, headers)
	}

	client := workroom.NewClient(rt.enrollment.ControlURL, rt.token, *workroomID, relay, dial)
	relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)
	relay.SetCommandHandler(func(_ context.Context, cmd workroom.Command) error {
		_, _ = fmt.Fprintf(stdout, "command %s seq=%d kind=%s run=%s\n", cmd.ID, cmd.CommandSeq, cmd.Kind, cmd.RunID)
		return nil
	})
	return client.Run(ctx)
}

func runWorkroomAdmit(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom admit", flag.ContinueOnError)
	workroomID := flags.String("workroom", "", "workroom UUID")
	profile := flags.String("profile", "", "optional target agent profile filter")
	requestID := flags.String("request", "", "optional execution_request UUID filter")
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

	admitted, err := rt.client.AdmitWorkroomRequest(ctx, rt.token, *workroomID, control.AdmitRequest{
		RequestID:          *requestID,
		TargetAgentProfile: *profile,
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, admitted)
}

func runWorkroomSwitch(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom switch", flag.ContinueOnError)
	switchID := flags.String("switch", "", "switch UUID")
	worktreeID := flags.String("worktree", "", "Control worktree UUID")
	worktreePath := flags.String("path", ".", "path inside the physical worktree")
	fromRunID := flags.String("from-run", "", "prior writer run UUID")
	fromSession := flags.String("from-session", "", "prior harness session id")
	sourceProvider := flags.String("source-provider", "", "prior harness provider (codex|claude|pi|omp|opencode|dsh)")
	targetKind := flags.String("target", "", "target agent harness kind")
	targetBinary := flags.String("target-binary", "", "optional target binary path for ccc --target-binary")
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

	// Resolve physical worktree identity via Goal 0012's worktreeid package.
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

	stopFn := func(stopCtx context.Context) (agentswitch.StopProof, error) {
		// Verify a durable WaitStopped receipt recorded by the supervised launcher
		// (`symmetryd launch` / `proc.StartTree` -> `RecordWorktreeRelease`) for this exact
		// `(local_worktree_id, from_run_id)`. Never accept unproven timeout or unmanaged PID kills.
		release, err := rt.store.WorktreeReleaseFor(stopCtx, identity.WorktreeID, *fromRunID)
		if err != nil {
			return agentswitch.StopProof{}, err
		}
		if release == nil || release.OSMechanism == "" {
			return agentswitch.StopProof{}, agentswitch.ErrStopUnproven
		}
		return agentswitch.StopProof{
			WaitStopped: true,
			OSMechanism: release.OSMechanism,
		}, nil
	}

	cccClient := agentswitch.NewClient()
	cccClient.TargetBinary = *targetBinary

	result, execErr := agentswitch.Execute(ctx, agentswitch.Deps{
		Store:       rt.store,
		Stop:        stopFn,
		Converter:   cccClient,
		GitStatus:   agentswitch.GitStatus,
		StagingRoot: stagingRoot,
	}, agentswitch.Request{
		SwitchID:     *switchID,
		WorktreeID:   *worktreeID,
		WorktreePath: identity.Toplevel,
		StagingRoot:  stagingRoot,
		TargetKind:   *targetKind,
		FromRunID:    *fromRunID,
		FromSession:  *fromSession,
		Source: agentswitch.Source{
			Provider: *sourceProvider,
			ID:       *fromSession,
		},
		Context: agentswitch.ContextInputs{
			TargetKind: *targetKind,
		},
	})
	if result.Blocked {
		return execErr
	}

	// Journal stop-proof and completion receipts in the scrubbed outbox BEFORE HTTP submission (P1-09).
	stopPayload, err := json.Marshal(map[string]any{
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
	stopOutboxID := "stop_proof:" + *switchID
	if err := rt.journalOutbox(ctx, stopOutboxID, replay.StopProofKind(*switchID), stopPayload); err != nil {
		return err
	}
	if _, err := rt.client.SubmitReceipt(ctx, rt.token, "stop_proof", *switchID, stopPayload); err == nil {
		_ = rt.store.AckOutbox(ctx, stopOutboxID)
	} else {
		return fmt.Errorf("submit stop proof (journaled for replay): %w", err)
	}

	outcome := "completed"
	if execErr != nil {
		outcome = "aborted"
	}
	completionBody, err := agentswitch.BuildCompletionBody(*switchID, *worktreeID, *fromRunID, result, outcome, execErr)
	if err != nil {
		return err
	}
	completionOutboxID := "switch_completion:" + *switchID
	if err := rt.journalOutbox(ctx, completionOutboxID, replay.SwitchCompletionKind(*switchID), completionBody); err != nil {
		return err
	}
	ack, err := rt.client.SubmitSwitchCompletion(ctx, rt.token, *switchID, completionBody)
	if err != nil {
		return fmt.Errorf("submit switch completion (journaled for replay): %w", err)
	}
	_ = rt.store.AckOutbox(ctx, completionOutboxID)

	return writeJSON(stdout, map[string]any{
		"switch_id": *switchID,
		"state":     ack.State,
		"fidelity":  result.Fidelity,
		"replayed":  ack.Replayed,
	})
}

func runWorkroomStageRelay(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("workroom stage-relay", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the physical worktree")
	if err := flags.Parse(args); err != nil {
		return err
	}
	identity, err := worktreeid.Resolve(ctx, *path)
	if err != nil {
		return err
	}
	candidate, err := agentswitch.StageRelayCandidate(ctx, identity.Toplevel, agentswitch.RelayStageOptions{})
	if err != nil {
		return err
	}
	return writeJSON(stdout, candidate)
}
