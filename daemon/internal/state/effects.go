package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// EffectPhase tracks durable pre-send vs post-send state for an external effect
// (`git push`, PR creation, PR review submission) before any provider write.
const (
	EffectPhaseAdmitted  = "admitted"
	EffectPhasePushing   = "pushing"
	EffectPhasePushed    = "pushed"
	EffectPhaseCreating  = "creating"
	EffectPhasePosted    = "posted"
	EffectPhaseReconcile = "reconciling"
	EffectPhaseSettled   = "settled"
)

// ExternalEffectJournal records durable local state per canonical action_key so
// crash recovery never re-pushes or re-POSTs blindly when a prior send may have
// landed.
type ExternalEffectJournal struct {
	ActionKey       string
	Kind            string
	Phase           string
	State           string
	Detail          string
	DestinationJSON string
	UpdatedAt       time.Time
}

// GetExternalEffectJournal returns the persisted phase for actionKey, or nil if absent.
func (s *Store) GetExternalEffectJournal(ctx context.Context, actionKey string) (*ExternalEffectJournal, error) {
	if s == nil {
		return nil, nil
	}
	var row ExternalEffectJournal
	var updated string
	err := s.readDB.QueryRowContext(ctx, `
		SELECT action_key, kind, phase, state, detail, destination_json, updated_at
		FROM external_effect_journals
		WHERE action_key = ?`, actionKey).
		Scan(&row.ActionKey, &row.Kind, &row.Phase, &row.State, &row.Detail, &row.DestinationJSON, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read external effect journal %s: %w", actionKey, classify(err))
	}
	row.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	return &row, nil
}

// ClaimFreshSend atomically claims a single-winner fresh send transition in SQLite
// BEFORE any external push or POST. Returns (true, "", nil) if this caller won the
// claim, or (false, existingPhase, nil) if a prior send phase already existed.
func (s *Store) ClaimFreshSend(ctx context.Context, entry ExternalEffectJournal) (bool, string, error) {
	if s == nil {
		return false, "", errors.New("state: nil store cannot claim fresh send")
	}
	if entry.ActionKey == "" {
		return false, "", errors.New("state: action_key is required for ClaimFreshSend")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return false, "", fmt.Errorf("begin claim fresh send %s: %w", entry.ActionKey, classify(err))
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := tx.ExecContext(ctx, `
		INSERT INTO external_effect_journals (action_key, kind, phase, state, detail, destination_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(action_key) DO NOTHING`,
		entry.ActionKey, entry.Kind, entry.Phase, entry.State, entry.Detail, entry.DestinationJSON, now)
	if err != nil {
		return false, "", fmt.Errorf("insert fresh send claim %s: %w", entry.ActionKey, classify(err))
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, "", err
	}
	if affected == 1 {
		if err := tx.Commit(); err != nil {
			return false, "", fmt.Errorf("commit fresh send claim %s: %w", entry.ActionKey, classify(err))
		}
		return true, "", nil
	}

	var existingPhase string
	if err := tx.QueryRowContext(ctx, `SELECT phase FROM external_effect_journals WHERE action_key = ?`, entry.ActionKey).
		Scan(&existingPhase); err != nil {
		return false, "", fmt.Errorf("read existing send phase %s: %w", entry.ActionKey, classify(err))
	}
	if existingPhase == "" || existingPhase == EffectPhaseAdmitted {
		updateRes, err := tx.ExecContext(ctx, `
			UPDATE external_effect_journals
			SET kind = ?, phase = ?, state = ?, detail = ?,
				destination_json = CASE WHEN ? != '' THEN ? ELSE destination_json END,
				updated_at = ?
			WHERE action_key = ? AND (phase = '' OR phase = ?)`,
			entry.Kind, entry.Phase, entry.State, entry.Detail,
			entry.DestinationJSON, entry.DestinationJSON, now,
			entry.ActionKey, EffectPhaseAdmitted)
		if err != nil {
			return false, "", fmt.Errorf("transition admitted send claim %s: %w", entry.ActionKey, classify(err))
		}
		if rows, _ := updateRes.RowsAffected(); rows == 1 {
			if err := tx.Commit(); err != nil {
				return false, "", fmt.Errorf("commit admitted send claim %s: %w", entry.ActionKey, classify(err))
			}
			return true, "", nil
		}
	}
	return false, existingPhase, nil
}

// UpsertExternalEffectJournal atomically records the current phase before or after
// an external write, preserving any previously recorded destination_json when empty.
func (s *Store) UpsertExternalEffectJournal(ctx context.Context, entry ExternalEffectJournal) error {
	if s == nil {
		return nil
	}
	if entry.ActionKey == "" {
		return errors.New("state: action_key is required for external effect journal")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.writeDB.ExecContext(ctx, `
		INSERT INTO external_effect_journals (action_key, kind, phase, state, detail, destination_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(action_key) DO UPDATE SET
			kind = excluded.kind,
			phase = excluded.phase,
			state = excluded.state,
			detail = excluded.detail,
			destination_json = CASE WHEN excluded.destination_json != '' THEN excluded.destination_json ELSE external_effect_journals.destination_json END,
			updated_at = excluded.updated_at`,
		entry.ActionKey, entry.Kind, entry.Phase, entry.State, entry.Detail, entry.DestinationJSON, now)
	if err != nil {
		return fmt.Errorf("upsert external effect journal %s: %w", entry.ActionKey, classify(err))
	}
	return nil
}
