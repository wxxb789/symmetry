package gdd

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// StoreJournal adapts *state.Store to EffectJournal for SQLite-backed pre-send journaling.
type StoreJournal struct {
	Store *state.Store
}

// GetPhase returns the last recorded phase for actionKey, or "".
func (j StoreJournal) GetPhase(ctx context.Context, actionKey string) (string, error) {
	if j.Store == nil {
		return "", errors.New("gdd: store journal requires a non-nil store")
	}
	entry, err := j.Store.GetExternalEffectJournal(ctx, actionKey)
	if err != nil || entry == nil {
		return "", err
	}
	return entry.Phase, nil
}

// GetDestination returns the persisted trusted destination metadata for actionKey, if any.
func (j StoreJournal) GetDestination(ctx context.Context, actionKey string) (*PersistedDestination, error) {
	if j.Store == nil {
		return nil, errors.New("gdd: store journal requires a non-nil store")
	}
	entry, err := j.Store.GetExternalEffectJournal(ctx, actionKey)
	if err != nil || entry == nil || entry.DestinationJSON == "" {
		return nil, err
	}
	var dest PersistedDestination
	if err := json.Unmarshal([]byte(entry.DestinationJSON), &dest); err != nil {
		return nil, err
	}
	return &dest, nil
}

// ClaimFreshSend atomically claims single-winner send authority and persists trusted
// destination coordinates in SQLite BEFORE any push or POST.
func (j StoreJournal) ClaimFreshSend(ctx context.Context, actionKey, kind, phase, effectState, detail string, dest *PersistedDestination) (bool, string, error) {
	if j.Store == nil {
		return false, "", errors.New("gdd: store journal requires a non-nil store")
	}
	destJSON := ""
	if dest != nil {
		if raw, err := json.Marshal(dest); err == nil {
			destJSON = string(raw)
		}
	}
	return j.Store.ClaimFreshSend(ctx, state.ExternalEffectJournal{
		ActionKey:       actionKey,
		Kind:            kind,
		Phase:           phase,
		State:           effectState,
		Detail:          detail,
		DestinationJSON: destJSON,
	})
}

// SetPhase atomically persists the current effect phase in SQLite.
func (j StoreJournal) SetPhase(ctx context.Context, actionKey, kind, phase, effectState, detail string) error {
	if j.Store == nil {
		return errors.New("gdd: store journal requires a non-nil store")
	}
	return j.Store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey: actionKey,
		Kind:      kind,
		Phase:     phase,
		State:     effectState,
		Detail:    detail,
	})
}
