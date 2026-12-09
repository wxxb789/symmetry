package agentswitch

import (
	"encoding/json"
	"errors"
)

type completionFidelity struct {
	Converted           bool    `json:"converted"`
	Installed           bool    `json:"installed"`
	Loaded              bool    `json:"loaded"`
	Resumed             *bool   `json:"resumed"`
	SeededTargetSession *string `json:"seeded_target_session_id"`
	Losses              Losses  `json:"losses"`
}

type completionPayload struct {
	SchemaVersion string             `json:"schema_version"`
	SwitchID      string             `json:"switch_id"`
	WorktreeID    string             `json:"worktree_id"`
	FromRunID     string             `json:"from_run_id"`
	Outcome       string             `json:"outcome"`
	StopProof     StopProof          `json:"stop_proof"`
	Fidelity      completionFidelity `json:"fidelity"`
	Error         string             `json:"error,omitempty"`
}

// BuildCompletionBody renders the exact control completion receipt for a switch result.
func BuildCompletionBody(switchID, worktreeID, fromRunID string, result Result, outcome string, failure error) ([]byte, error) {
	if outcome != "completed" && outcome != "aborted" {
		return nil, errors.New("switch completion outcome must be completed or aborted")
	}
	if !validStopProof(result.StopProof) {
		return nil, ErrStopUnproven
	}

	var seeded *string
	if result.Fidelity.SeededTargetSession != "" {
		value := result.Fidelity.SeededTargetSession
		seeded = &value
	}

	payload := completionPayload{
		SchemaVersion: "symmetry.v2.switch_completion",
		SwitchID:      switchID,
		WorktreeID:    worktreeID,
		FromRunID:     fromRunID,
		Outcome:       outcome,
		StopProof:     result.StopProof,
		Fidelity: completionFidelity{
			Converted:           result.Fidelity.Converted,
			Installed:           result.Fidelity.Installed,
			Loaded:              result.Fidelity.Loaded,
			Resumed:             result.Fidelity.Resumed,
			SeededTargetSession: seeded,
			Losses:              result.Fidelity.Losses,
		},
	}
	if failure != nil {
		payload.Error = failure.Error()
	}
	return json.Marshal(payload)
}
