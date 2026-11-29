package state

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// QueueLateGoalUsage records final accounting under a fence retained during
// execution cleanup. It never creates a RunJournal.
func (store *Store) QueueLateGoalUsage(key RunKey, usage protocol.Usage) (lateGoalUsageLedger, error) {
	if err := validateKey(key); err != nil {
		return lateGoalUsageLedger{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return lateGoalUsageLedger{}, err
	}
	ledger, err := store.loadLateGoalUsageLocked(key)
	if err != nil {
		return lateGoalUsageLedger{}, err
	}
	delivery := GoalDelivery{Kind: GoalDeliveryUsage, DeliveryID: usage.UsageKey, Fence: ledger.Fence, Ready: true, Usage: &usage}
	if err := prepareGoalDelivery(ledger.RunID, &delivery); err != nil {
		return lateGoalUsageLedger{}, err
	}
	for _, pending := range ledger.PendingUsageDeliveries {
		if pending.DeliveryID != delivery.DeliveryID {
			continue
		}
		if pending.PayloadDigest == delivery.PayloadDigest && equalGoalDelivery(pending, delivery) {
			return ledger, nil
		}
		return lateGoalUsageLedger{}, ErrGoalDeliveryConflict
	}
	for _, retired := range ledger.RetiredDeliveries {
		if retired.Delivery.DeliveryID == delivery.DeliveryID {
			return lateGoalUsageLedger{}, ErrGoalDeliveryConflict
		}
	}
	for _, delivered := range ledger.DeliveredDeliveries {
		if delivered.DeliveryID == delivery.DeliveryID {
			if delivered.PayloadDigest == delivery.PayloadDigest && equalGoalDelivery(delivered, delivery) {
				return ledger, nil
			}
			return lateGoalUsageLedger{}, ErrGoalDeliveryConflict
		}
	}
	ledger.PendingUsageDeliveries = append(ledger.PendingUsageDeliveries, delivery)
	ledger.UpdatedAt = time.Now().UTC()
	if err := store.saveLateGoalUsageLocked(ledger); err != nil {
		return lateGoalUsageLedger{}, err
	}
	return ledger, nil
}

func (store *Store) LoadLateGoalUsage(key RunKey) (lateGoalUsageLedger, error) {
	if err := validateKey(key); err != nil {
		return lateGoalUsageLedger{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return lateGoalUsageLedger{}, err
	}
	return store.loadLateGoalUsageLocked(key)
}

func (store *Store) ListLateGoalUsage() ([]lateGoalUsageLedger, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if err := store.ensureOpenLocked(); err != nil {
		return nil, err
	}
	if err := store.ensureLateGoalUsageDirLocked(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(store.lateGoalUsageDir())
	if err != nil {
		return nil, errors.New("list late Goal usage ledgers")
	}
	result := make([]lateGoalUsageLedger, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !isLateGoalUsageFile(entry.Name()) {
			continue
		}
		ledger, err := store.loadLateGoalUsagePathLocked(filepath.Join(store.lateGoalUsageDir(), entry.Name()))
		if err != nil {
			return nil, err
		}
		result = append(result, ledger)
	}
	sort.Slice(result, func(left, right int) bool {
		return result[left].RunID < result[right].RunID || (result[left].RunID == result[right].RunID && result[left].Generation < result[right].Generation)
	})
	return result, nil
}

func (store *Store) MarkLateGoalUsageDelivered(key RunKey, deliveryID, payloadDigest string) (lateGoalUsageLedger, error) {
	return store.mutateLateGoalUsage(key, func(ledger *lateGoalUsageLedger) error {
		for _, delivered := range ledger.DeliveredDeliveries {
			if delivered.DeliveryID != deliveryID {
				continue
			}
			if delivered.PayloadDigest != payloadDigest {
				return ErrGoalDeliveryConflict
			}
			return nil
		}
		for index, delivery := range ledger.PendingUsageDeliveries {
			if delivery.DeliveryID != deliveryID {
				continue
			}
			if delivery.PayloadDigest != payloadDigest {
				return ErrGoalDeliveryConflict
			}
			ledger.PendingUsageDeliveries = append(ledger.PendingUsageDeliveries[:index], ledger.PendingUsageDeliveries[index+1:]...)
			ledger.DeliveredDeliveries = append(ledger.DeliveredDeliveries, delivery)
			return nil
		}
		return errors.New("late Goal usage delivery is not pending")
	})
}

func (store *Store) RetireLateGoalUsage(key RunKey, deliveryID, payloadDigest string, statusCode int, code, message string, retiredAt time.Time) (lateGoalUsageLedger, error) {
	return store.mutateLateGoalUsage(key, func(ledger *lateGoalUsageLedger) error {
		if statusCode < 400 || statusCode > 599 || !validRequiredString(code, 256) || !validRequiredString(message, 4096) || retiredAt.IsZero() {
			return errors.New("late Goal usage retirement is invalid")
		}
		for index, delivery := range ledger.PendingUsageDeliveries {
			if delivery.DeliveryID != deliveryID {
				continue
			}
			if delivery.PayloadDigest != payloadDigest {
				return ErrGoalDeliveryConflict
			}
			ledger.PendingUsageDeliveries = append(ledger.PendingUsageDeliveries[:index], ledger.PendingUsageDeliveries[index+1:]...)
			ledger.RetiredDeliveries = append(ledger.RetiredDeliveries, goalDeliveryRetirement{Delivery: delivery, StatusCode: statusCode, Code: code, Message: message, RetiredAt: retiredAt.UTC()})
			return nil
		}
		return errors.New("late Goal usage delivery is not pending")
	})
}

func (store *Store) archiveLateGoalUsageLocked(journal RunJournal) error {
	retiredUsage := make([]goalDeliveryRetirement, 0, len(journal.RetiredGoalDeliveries))
	for _, retired := range journal.RetiredGoalDeliveries {
		if retired.Delivery.Kind == GoalDeliveryUsage {
			retiredUsage = append(retiredUsage, retired)
		}
	}
	deliveredUsage := make([]GoalDelivery, 0, len(journal.DeliveredGoalDeliveries))
	for _, delivered := range journal.DeliveredGoalDeliveries {
		if delivered.Kind == GoalDeliveryUsage {
			deliveredUsage = append(deliveredUsage, delivered)
		}
	}
	ledger := lateGoalUsageLedger{SchemaVersion: lateGoalUsageLedgerSchemaVersion, RunID: journal.RunID, Generation: journal.Generation, Fence: journal.Fence(), DeliveredDeliveries: deliveredUsage, RetiredDeliveries: retiredUsage, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if existing, err := store.loadLateGoalUsageLocked(journal.Key()); err == nil {
		if existing.Fence != ledger.Fence {
			return ErrGoalDeliveryConflict
		}
		if len(existing.RetiredDeliveries) == 0 && len(ledger.RetiredDeliveries) != 0 {
			existing.RetiredDeliveries = ledger.RetiredDeliveries
			existing.UpdatedAt = time.Now().UTC()
		}
		if len(existing.DeliveredDeliveries) == 0 && len(ledger.DeliveredDeliveries) != 0 {
			existing.DeliveredDeliveries = ledger.DeliveredDeliveries
			existing.UpdatedAt = time.Now().UTC()
		}
		if len(existing.RetiredDeliveries) != 0 || len(existing.DeliveredDeliveries) != 0 {
			return store.saveLateGoalUsageLocked(existing)
		}
		return nil
	} else if !IsNotFound(err) {
		return err
	}
	return store.saveLateGoalUsageLocked(ledger)
}
