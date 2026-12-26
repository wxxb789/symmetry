package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	if rt == nil || rt.client == nil || rt.store == nil {
		return errors.New("interactive terminal: daemon runtime is incomplete")
	}
	if admitted == nil || admitted.RunID == "" {
		return errors.New("interactive terminal: admitted run is missing")
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()

	payload, err := buildInteractiveTerminalPayload(rt, admitted, transitionID, state)
	if err != nil {
		return err
	}
	outboxID := "run_terminal:" + admitted.RunID + ":" + transitionID
	if err := rt.journalOutbox(cleanupCtx, outboxID, replay.TerminalKind(admitted.RunID, transitionID), payload); err != nil {
		return fmt.Errorf("journal interactive terminal transition: %w", err)
	}

	token := admitted.RunToken
	if strings.TrimSpace(token) == "" {
		token = rt.token
	}
	if _, err := rt.client.SubmitTerminal(cleanupCtx, token, admitted.RunID, transitionID, payload); err != nil {
		if isTerminalAlreadySettled(err) {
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
		Generation:    admitted.Generation,
		ClaimId:       admitted.ClaimID,
		TransitionId:  transitionID,
		State:         state,
		RuntimeEpoch:  admitted.RuntimeEpoch,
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

func isTerminalAlreadySettled(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && apiErr.Code == "terminal_already_settled"
}

// settleUnstartedAdmittedRun ends an admitted interactive Run that never reached
// StartTurn (for example, no agent argv or live relay startup failure).
func settleUnstartedAdmittedRun(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) error {
	if admitted == nil || strings.TrimSpace(admitted.RunID) == "" {
		return nil
	}
	transitionID := "no-launch-" + sha256Hex([]byte(admitted.RunID))[:32]
	return submitInteractiveTerminal(ctx, rt, admitted, transitionID, "failed")
}
