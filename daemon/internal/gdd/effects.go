package gdd

import (
	"context"
	"encoding/json"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func journalPhase(ctx context.Context, journal EffectJournal, actionKey string) (string, error) {
	entry, err := journal.GetExternalEffectJournal(ctx, actionKey)
	if err != nil || entry == nil {
		return "", err
	}
	return entry.Phase, nil
}

// JournalDestination decodes the trusted destination persisted for actionKey before a
// possible external send, or nil when none exists.
func JournalDestination(ctx context.Context, journal EffectJournal, actionKey string) (*PersistedDestination, error) {
	entry, err := journal.GetExternalEffectJournal(ctx, actionKey)
	if err != nil || entry == nil || entry.DestinationJSON == "" {
		return nil, err
	}
	var destination PersistedDestination
	if err := json.Unmarshal([]byte(entry.DestinationJSON), &destination); err != nil {
		return nil, err
	}
	return &destination, nil
}

func claimJournal(
	ctx context.Context,
	journal EffectJournal,
	actionKey, kind, phase, effectState, detail string,
	destination *PersistedDestination,
) (bool, string, error) {
	destinationJSON := ""
	if destination != nil {
		raw, err := json.Marshal(destination)
		if err != nil {
			return false, "", err
		}
		destinationJSON = string(raw)
	}
	return journal.ClaimFreshSend(ctx, state.ExternalEffectJournal{
		ActionKey:       actionKey,
		Kind:            kind,
		Phase:           phase,
		State:           effectState,
		Detail:          detail,
		DestinationJSON: destinationJSON,
	})
}

func setJournalPhase(ctx context.Context, journal EffectJournal, actionKey, kind, phase, effectState, detail string) error {
	return journal.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey: actionKey,
		Kind:      kind,
		Phase:     phase,
		State:     effectState,
		Detail:    detail,
	})
}
