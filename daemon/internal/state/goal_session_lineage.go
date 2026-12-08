package state

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"time"
)

const (
	// goalSessionLineageStateFree means no local launch reservation remains
	// for the lineage. Every other state blocks a replacement launch.
	goalSessionLineageStateFree      goalSessionLineageState = "free"
	goalSessionLineageStateReserved  goalSessionLineageState = "reserved"
	goalSessionLineageStateLaunching goalSessionLineageState = "launching"
	goalSessionLineageStateAttached  goalSessionLineageState = "attached"
	goalSessionLineageStateUncertain goalSessionLineageState = "uncertain"
)

// goalSessionLineageKey is the retry identity shared across GoalRevision,
// RunID, and Generation so a fenced retry cannot bypass an unresolved launch.
type goalSessionLineageKey struct {
	GoalID     string `json:"goal_id"`
	WorkItemID string `json:"work_item_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
}

// goalSessionLineageState is the strongest local recovery fact derived from
// durable journals for a lineage.
type goalSessionLineageState string

// goalSessionLineageStatusValue is the durable launch barrier returned to
// admission code. Only an empty/free status permits a new lineage launch.
type goalSessionLineageStatusValue struct {
	Lineage     goalSessionLineageKey
	State       goalSessionLineageState
	Blocking    bool
	SessionKeys []GoalSessionKey
}

func (status goalSessionLineageStatusValue) BlocksNewLaunch() bool {
	return status.Blocking
}

func (status goalSessionLineageStatusValue) blockingError() error {
	if !status.BlocksNewLaunch() {
		return nil
	}
	if status.State == goalSessionLineageStateUncertain || status.State == goalSessionLineageStateLaunching {
		return ErrGoalSessionUncertain
	}
	return ErrGoalSessionConflict
}

type goalSessionLineageIndex struct {
	SchemaVersion int                       `json:"schema_version"`
	Lineage       goalSessionLineageKey     `json:"lineage"`
	Dirty         bool                      `json:"dirty,omitempty"`
	Entries       []goalSessionLineageEntry `json:"entries"`
}

type goalSessionLineageEntry struct {
	SessionKey GoalSessionKey          `json:"session_key"`
	State      goalSessionLineageState `json:"state"`
	UpdatedAt  time.Time               `json:"updated_at"`
}

// CheckGoalSessionLineage returns the durable local barrier for one
// Goal/WorkItem/Task lineage, rebuilding dirty or missing indexes from
// authoritative journals and failing closed on uncertainty.
func (store *Store) CheckGoalSessionLineage(lineage goalSessionLineageKey) (goalSessionLineageStatusValue, error) {
	if err := validateGoalSessionLineageKey(lineage); err != nil {
		return goalSessionLineageStatusValue{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return goalSessionLineageStatusValue{}, err
	}
	return store.checkGoalSessionLineageLocked(lineage)
}

func (store *Store) checkGoalSessionLineageLocked(lineage goalSessionLineageKey) (goalSessionLineageStatusValue, error) {
	index, err := store.loadGoalSessionLineageIndexLocked(lineage)
	if IsNotFound(err) || (err == nil && index.Dirty) {
		if err := store.refreshGoalSessionLineageIndexLocked(lineage); err != nil {
			return goalSessionLineageStatusValue{}, err
		}
		index, err = store.loadGoalSessionLineageIndexLocked(lineage)
	}
	if err != nil {
		return goalSessionLineageStatusValue{}, err
	}
	return goalSessionLineageStatus(index), nil
}

// beginGoalSessionLineageMutationLocked writes a durable dirty marker before
// mutating a session journal so crashes between writes force a journal scan.
func (store *Store) beginGoalSessionLineageMutationLocked(lineage goalSessionLineageKey) error {
	if err := validateGoalSessionLineageKey(lineage); err != nil {
		return err
	}
	return store.saveGoalSessionLineageIndexLocked(goalSessionLineageIndex{
		SchemaVersion: goalSessionLineageSchemaVersion,
		Lineage:       lineage,
		Dirty:         true,
		Entries:       []goalSessionLineageEntry{},
	})
}

func (store *Store) refreshGoalSessionLineageIndexLocked(lineage goalSessionLineageKey) error {
	if err := validateGoalSessionLineageKey(lineage); err != nil {
		return err
	}
	journals, err := store.listGoalSessionsLocked()
	if err != nil {
		return err
	}
	entries := make([]goalSessionLineageEntry, 0)
	for _, journal := range journals {
		state := goalSessionLineageStateForJournal(journal)
		if journal.LineageKey() != lineage || state == goalSessionLineageStateFree {
			continue
		}
		entries = append(entries, goalSessionLineageEntry{
			SessionKey: journal.Key(),
			State:      state,
			UpdatedAt:  journal.UpdatedAt,
		})
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].SessionKey.GoalID == entries[right].SessionKey.GoalID {
			return entries[left].SessionKey.LocalHandleID < entries[right].SessionKey.LocalHandleID
		}
		return entries[left].SessionKey.GoalID < entries[right].SessionKey.GoalID
	})
	return store.saveGoalSessionLineageIndexLocked(goalSessionLineageIndex{
		SchemaVersion: goalSessionLineageSchemaVersion,
		Lineage:       lineage,
		Entries:       entries,
	})
}

func (store *Store) loadGoalSessionLineageIndexLocked(lineage goalSessionLineageKey) (goalSessionLineageIndex, error) {
	if err := validateGoalSessionLineageKey(lineage); err != nil {
		return goalSessionLineageIndex{}, err
	}
	var index goalSessionLineageIndex
	path := store.goalSessionLineagePath(lineage)
	if err := store.readJSONWithLimit(path, "goal session lineage index", &index, maxJournalFileBytes); err != nil {
		return goalSessionLineageIndex{}, err
	}
	if err := validateGoalSessionLineageIndex(index); err != nil {
		return goalSessionLineageIndex{}, errors.New("invalid goal session lineage index")
	}
	if index.Lineage != lineage || filepath.Base(path) != filepath.Base(store.goalSessionLineagePath(index.Lineage)) {
		return goalSessionLineageIndex{}, errors.New("goal session lineage index does not match requested lineage")
	}
	return index, nil
}

func (store *Store) saveGoalSessionLineageIndexLocked(index goalSessionLineageIndex) error {
	if err := validateGoalSessionLineageIndex(index); err != nil {
		return err
	}
	if err := store.ensureGoalSessionsDirLocked(); err != nil {
		return fmt.Errorf("create goal session lineage index directory: %w", err)
	}
	return store.writeJSONWithLimit(store.goalSessionLineagePath(index.Lineage), index, "goal session lineage index", maxJournalFileBytes)
}

func goalSessionLineageStatus(index goalSessionLineageIndex) goalSessionLineageStatusValue {
	status := goalSessionLineageStatusValue{Lineage: index.Lineage, State: goalSessionLineageStateFree}
	if len(index.Entries) == 0 {
		return status
	}
	status.Blocking = true
	status.SessionKeys = make([]GoalSessionKey, 0, len(index.Entries))
	for _, entry := range index.Entries {
		status.SessionKeys = append(status.SessionKeys, entry.SessionKey)
		if lineageStateRank(entry.State) > lineageStateRank(status.State) {
			status.State = entry.State
		}
	}
	sort.Slice(status.SessionKeys, func(left, right int) bool {
		if status.SessionKeys[left].GoalID == status.SessionKeys[right].GoalID {
			return status.SessionKeys[left].LocalHandleID < status.SessionKeys[right].LocalHandleID
		}
		return status.SessionKeys[left].GoalID < status.SessionKeys[right].GoalID
	})
	return status
}

func goalSessionLineageStateForJournal(journal GoalSessionJournal) goalSessionLineageState {
	if journal.isFullyClosed() {
		return goalSessionLineageStateFree
	}
	if journal.LaunchState == GoalSessionLaunchStateUncertain || journal.NeedsReconciliation() {
		return goalSessionLineageStateUncertain
	}
	switch journal.LaunchState {
	case GoalSessionLaunchStateIntent:
		return goalSessionLineageStateReserved
	case GoalSessionLaunchStateLaunching:
		return goalSessionLineageStateLaunching
	case GoalSessionLaunchStateAttached:
		return goalSessionLineageStateAttached
	default:
		// Conservative fallback if called before validateGoalSessionJournal.
		return goalSessionLineageStateUncertain
	}
}

func lineageStateRank(state goalSessionLineageState) int {
	switch state {
	case goalSessionLineageStateReserved:
		return 1
	case goalSessionLineageStateAttached:
		return 2
	case goalSessionLineageStateLaunching:
		return 3
	case goalSessionLineageStateUncertain:
		return 4
	default:
		return 0
	}
}

func validateGoalSessionLineageIndex(index goalSessionLineageIndex) error {
	if index.SchemaVersion != goalSessionLineageSchemaVersion || validateGoalSessionLineageKey(index.Lineage) != nil || len(index.Entries) > 4096 {
		return errors.New("goal session lineage index is invalid")
	}
	seen := make(map[GoalSessionKey]struct{}, len(index.Entries))
	for _, entry := range index.Entries {
		if err := validateGoalSessionKey(entry.SessionKey); err != nil || !validGoalSessionLineageState(entry.State) || entry.State == goalSessionLineageStateFree || entry.UpdatedAt.IsZero() {
			return errors.New("goal session lineage index is invalid")
		}
		if _, exists := seen[entry.SessionKey]; exists {
			return errors.New("goal session lineage index is invalid")
		}
		seen[entry.SessionKey] = struct{}{}
	}
	return nil
}

func validateGoalSessionLineageKey(lineage goalSessionLineageKey) error {
	if !validRequiredString(lineage.GoalID, 4096) || len(lineage.WorkItemID) > 4096 || len(lineage.TaskID) > 4096 {
		return errors.New("goal session lineage key is invalid")
	}
	return nil
}

func validGoalSessionLineageState(value goalSessionLineageState) bool {
	switch value {
	case goalSessionLineageStateReserved, goalSessionLineageStateLaunching, goalSessionLineageStateAttached, goalSessionLineageStateUncertain:
		return true
	default:
		return false
	}
}
