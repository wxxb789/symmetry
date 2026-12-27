package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
)

// submitInteractiveTerminal durably journals one terminal transition, sends the
// exact scrubbed payload, and acknowledges the outbox row only after Control
// accepts (or replays) the receipt. A dropped ACK leaves the row pending for
// replay with the same transition ID and bytes.
func submitInteractiveTerminal(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	transitionID, state string,
) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()
	return sendInteractiveTerminal(cleanupCtx, rt, admitted, transitionID, state)
}

func sendInteractiveTerminal(cleanupCtx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun, transitionID, state string) error {
	if rt == nil || rt.client == nil || rt.store == nil {
		return errors.New("interactive terminal: daemon runtime is incomplete")
	}
	if admitted == nil || admitted.RunID == "" {
		return errors.New("interactive terminal: admitted run is missing")
	}
	payload, outboxID, err := journalInteractiveTerminal(cleanupCtx, rt, admitted, transitionID, state)
	if err != nil {
		return err
	}
	return deliverInteractiveTerminal(cleanupCtx, rt, admitted, transitionID, outboxID, payload)
}

func journalInteractiveTerminal(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun, transitionID, state string) ([]byte, string, error) {
	payload, err := buildInteractiveTerminalPayload(rt, admitted, transitionID, state)
	if err != nil {
		return nil, "", err
	}
	outboxID := "run_terminal:" + admitted.RunID + ":" + transitionID
	if err := rt.journalPreScrubbedOutbox(ctx, outboxID, replay.TerminalKind(admitted.RunID, transitionID), payload); err != nil {
		return nil, "", fmt.Errorf("journal interactive terminal transition: %w", err)
	}
	return payload, outboxID, nil
}

func deliverInteractiveTerminal(cleanupCtx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun, transitionID, outboxID string, payload []byte) error {
	token := admitted.RunToken
	if strings.TrimSpace(token) == "" {
		token = rt.token
	}
	if _, err := rt.client.SubmitTerminal(cleanupCtx, token, admitted.RunID, transitionID, payload); err != nil {
		if replay.IsTerminalAlreadySettled(err) {
			_ = rt.store.AckOutbox(cleanupCtx, outboxID)
			return nil
		}
		return fmt.Errorf("settle interactive run %s (journaled for replay): %w", admitted.RunID, err)
	}
	_ = rt.store.AckOutbox(cleanupCtx, outboxID)
	return nil
}

func buildInteractiveTerminalPayload(
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	transitionID, state string,
) ([]byte, error) {
	raw, err := json.Marshal(gen.TerminalTransition{
		SchemaVersion: "symmetry.v2.terminal_transition",

		ClaimId:      admitted.ClaimID,
		TransitionId: transitionID,
		State:        state,
	})
	if err != nil {
		return nil, fmt.Errorf("encode interactive terminal transition: %w", err)
	}
	scrubbed, err := rt.scrubStructured(raw)
	if err != nil {
		return nil, fmt.Errorf("scrub interactive terminal transition: %w", err)
	}
	return scrubbed, nil
}
