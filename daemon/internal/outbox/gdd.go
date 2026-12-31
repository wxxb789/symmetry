package outbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// A GDD Run whose terminal waits for Control's disposition of a stage receipt is
// bound to it by a `gdd_settlement:<actionKey>` effect journal row. The separate
// namespace keeps publication readback, which writes rows keyed by the bare
// action key, from overwriting the binding.
const (
	settlementKeyPrefix = "gdd_settlement:"
	settlementKind      = "gdd_stage_settlement"
	settlementPending   = "pending_receipt"
)

type runBinding struct {
	actionKey string
	RunID     string `json:"run_id"`
	ClaimID   string `json:"claim_id"`
}

// Effect is one external-effect (GDD stage) receipt.
func Effect(actionKey string, body []byte) Message {
	return Message{id: "gdd-effect:" + actionKey, kind: join(kindEffect, actionKey), payload: body}
}

// Settling binds an effect receipt to the Run it settles: the Run terminal
// (succeeded on acceptance, failed on definitive rejection) is journaled before
// the receipt row is retired.
func (m Message) Settling(runID, claimID string) Message {
	_, actionKey, _ := strings.Cut(m.kind, ":")
	m.settles = &runBinding{actionKey: actionKey, RunID: runID, ClaimID: claimID}
	return m
}

// EffectTerminalID derives the transition_id of a Run terminal settled by an
// effect, so crash retries journal the identical row.
func EffectTerminalID(actionKey, runID, terminalState string) string {
	sum := sha256.Sum256([]byte(actionKey + "|" + runID + "|" + terminalState))
	return "gdd-term-" + hex.EncodeToString(sum[:16])
}

// GddTerminal is the terminal transition of one GDD stage Run.
func GddTerminal(runID, claimID, transitionID, terminalState string, exitCode int) (Message, error) {
	type outcome struct {
		ExitCode int `json:"exit_code"`
	}
	// Matches terminal-transition.schema.json (run_id is forbidden in the body).
	body, err := json.Marshal(struct {
		SchemaVersion string  `json:"schema_version"`
		ClaimID       string  `json:"claim_id"`
		TransitionID  string  `json:"transition_id"`
		State         string  `json:"state"`
		Outcome       outcome `json:"outcome"`
	}{"symmetry.v2.terminal_transition", claimID, transitionID, terminalState, outcome{exitCode}})
	if err != nil {
		return Message{}, err
	}
	message := Terminal(runID, transitionID, body)
	// GDD terminals keep their own durable row id so a row journaled before a
	// restart is recognised as the same effect.
	message.id = "gdd-term:" + runID + ":" + transitionID
	return message, nil
}

func (o *Outbox) bindRun(ctx context.Context, binding runBinding) error {
	meta, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	return o.Store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey:       settlementKeyPrefix + binding.actionKey,
		Kind:            settlementKind,
		Phase:           settlementPending,
		State:           "pending",
		DestinationJSON: string(meta),
	})
}

func (o *Outbox) closeBinding(ctx context.Context, actionKey, terminalState, destination string) error {
	return o.Store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey:       settlementKeyPrefix + actionKey,
		Kind:            settlementKind,
		Phase:           state.EffectPhaseSettled,
		State:           terminalState,
		DestinationJSON: destination,
	})
}

// settleEffect journals the bound Run terminal and then closes the binding,
// both before the effect row is acknowledged. A retry after either step finds
// the terminal row already durable.
func settleEffect(ctx context.Context, o *Outbox, r row, accepted bool) error {
	actionKey := r.subject
	journal, err := o.Store.GetExternalEffectJournal(ctx, settlementKeyPrefix+actionKey)
	if err != nil || journal == nil || journal.Kind != settlementKind ||
		journal.Phase != settlementPending || journal.DestinationJSON == "" {
		return err
	}
	var binding runBinding
	if err := json.Unmarshal([]byte(journal.DestinationJSON), &binding); err != nil {
		return err
	}
	terminalState, exitCode := "failed", 1
	if accepted {
		terminalState, exitCode = "succeeded", 0
	}
	terminal, err := GddTerminal(binding.RunID, binding.ClaimID,
		EffectTerminalID(actionKey, binding.RunID, terminalState), terminalState, exitCode)
	if err != nil {
		return err
	}
	if _, err := o.Journal(ctx, terminal); err != nil {
		return fmt.Errorf("journal deferred gdd terminal transition: %w", err)
	}
	return o.closeBinding(ctx, actionKey, terminalState, journal.DestinationJSON)
}
