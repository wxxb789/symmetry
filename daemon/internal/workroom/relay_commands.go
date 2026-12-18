package workroom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
)

// MatchingQuarantinedEventID returns the first nonempty tombstoned ID referenced by raw JSON.
func MatchingQuarantinedEventID(raw []byte, ids ...string) string {
	for _, id := range ids {
		if id != "" && bytes.Contains(raw, []byte(id)) {
			return id
		}
	}
	return ""
}

func steerTargetTurnID(command Command) string {
	var payload struct {
		TargetTurnID string `json:"target_turn_id"`
	}
	if err := json.Unmarshal(command.Payload, &payload); err != nil {
		return ""
	}
	return payload.TargetTurnID
}

func isTerminalReceiptState(state string) bool {
	return state == "applied" || state == "rejected" || state == "unknown"
}

func steerOutcomeForState(state string) (string, bool) {
	switch state {
	case "applied":
		return SteerOutcomeApplied, true
	case "rejected":
		return SteerOutcomeNotApplied, true
	case "unknown":
		return SteerOutcomeUnknown, true
	default:
		return "", false
	}
}

func isUnknownCommandOutcome(execErr error, commandCtx context.Context) bool {
	return errors.Is(execErr, context.DeadlineExceeded) ||
		errors.Is(commandCtx.Err(), context.DeadlineExceeded) ||
		errors.Is(execErr, ErrTransportUncertain)
}

func (r *Relay) sendDeliveryAck(ctx context.Context, command Command) error {
	if r.ackCommand != nil {
		return r.ackCommand(ctx, command)
	}
	if r.ackOutcome != nil {
		return r.ackOutcome(ctx, command, "")
	}
	if r.ackTurnOutcome != nil {
		return r.ackTurnOutcome(ctx, command, "", "")
	}
	return nil
}

func (r *Relay) sendSettlementAck(ctx context.Context, command Command, outcome, turnID string) error {
	if r.ackTurnOutcome != nil {
		return r.ackTurnOutcome(ctx, command, outcome, turnID)
	}
	if r.ackOutcome != nil {
		return r.ackOutcome(ctx, command, outcome)
	}
	if r.ackCommand != nil {
		return r.ackCommand(ctx, command)
	}
	return nil
}
