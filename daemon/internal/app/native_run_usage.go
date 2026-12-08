package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const nativeGoalUsageKey = "native-final"

type nativeUsageSnapshot struct {
	Total *nativeUsageCounters `json:"total"`
}

type nativeUsageCounters struct {
	CachedInputTokens     *int64 `json:"cached_input_tokens"`
	InputTokens           *int64 `json:"input_tokens"`
	OutputTokens          *int64 `json:"output_tokens"`
	ReasoningOutputTokens *int64 `json:"reasoning_output_tokens"`
	TotalTokens           *int64 `json:"total_tokens"`
}

func parseNativeUsageSnapshot(payload json.RawMessage) (state.NativeUsageObservation, bool) {
	if len(payload) == 0 {
		return state.NativeUsageObservation{}, false
	}
	var snapshot nativeUsageSnapshot
	if err := json.Unmarshal(payload, &snapshot); err != nil ||
		snapshot.Total == nil || snapshot.Total.CachedInputTokens == nil || snapshot.Total.InputTokens == nil ||
		snapshot.Total.OutputTokens == nil || snapshot.Total.ReasoningOutputTokens == nil || snapshot.Total.TotalTokens == nil ||
		*snapshot.Total.CachedInputTokens < 0 || *snapshot.Total.InputTokens < 0 || *snapshot.Total.OutputTokens < 0 ||
		*snapshot.Total.ReasoningOutputTokens < 0 || *snapshot.Total.TotalTokens < 0 {
		return state.NativeUsageObservation{}, false
	}
	return state.NativeUsageObservation{
		SchemaVersion:         state.NativeUsageObservationSchemaVersion,
		InputTokens:           *snapshot.Total.InputTokens,
		OutputTokens:          *snapshot.Total.OutputTokens,
		CachedInputTokens:     *snapshot.Total.CachedInputTokens,
		ReasoningOutputTokens: *snapshot.Total.ReasoningOutputTokens,
		TotalTokens:           *snapshot.Total.TotalTokens,
	}, true
}

func usageFromNativeObservation(observation state.NativeUsageObservation) harness.Usage {
	return harness.Usage{
		State:        harness.UsageUnknown,
		InputTokens:  observation.InputTokens,
		OutputTokens: observation.OutputTokens,
		CostMicrousd: "",
	}
}

func (daemon *daemon) queueNativeGoalUsage(ctx context.Context, key state.RunKey, result *harness.TaskResult) error {
	usage, shouldQueue, err := daemon.prepareNativeGoalUsage(key, result)
	if err != nil || !shouldQueue {
		return err
	}
	return daemon.queueNativeGoalUsageRecord(key, usage)
}

func (daemon *daemon) prepareNativeGoalUsage(key state.RunKey, result *harness.TaskResult) (protocol.Usage, bool, error) {
	return daemon.prepareNativeGoalUsageWithSnapshot(key, result, true)
}

// Creates the conservative recovery receipt: a cumulative usage observation is useful for
// ordinary finalization but is not proof of the final total after an unproven native stop.
func (daemon *daemon) prepareNativeUnknownGoalUsage(key state.RunKey) (protocol.Usage, bool, error) {
	return daemon.prepareNativeGoalUsageWithSnapshot(key, nil, false)
}

func (daemon *daemon) prepareNativeGoalUsageWithSnapshot(key state.RunKey, result *harness.TaskResult, allowSnapshot bool) (protocol.Usage, bool, error) {
	if !canonicalGoalRunID(key.RunID) {
		// Goal transport IDs are UUIDs in production; legacy/unit fixtures must not invent a
		// malformed accounting receipt from a descriptive run ID.
		return protocol.Usage{}, false, nil
	}
	journal, err := daemon.store.LoadJournal(key)
	if state.IsNotFound(err) {
		return protocol.Usage{}, false, nil
	}
	if err != nil {
		return protocol.Usage{}, false, err
	}
	for _, delivery := range journal.PendingGoalDeliveries {
		if delivery.Kind == state.GoalDeliveryUsage && delivery.DeliveryID == nativeGoalUsageKey {
			return protocol.Usage{}, false, nil
		}
	}
	for _, retired := range journal.RetiredGoalDeliveries {
		if retired.Delivery.Kind == state.GoalDeliveryUsage && retired.Delivery.DeliveryID == nativeGoalUsageKey {
			return protocol.Usage{}, false, nil
		}
	}
	for _, delivered := range journal.DeliveredGoalDeliveries {
		if delivered.Kind == state.GoalDeliveryUsage && delivered.DeliveryID == nativeGoalUsageKey {
			return protocol.Usage{}, false, nil
		}
	}

	observed := harness.Usage{}
	hasSnapshot := false
	observedAt := daemon.now().UTC()
	cachedInputTokens := int64(0)
	hasCachedInputTokens := false
	if allowSnapshot && journal.NativeUsageObservation != nil {
		observation := *journal.NativeUsageObservation
		observed = usageFromNativeObservation(observation)
		cachedInputTokens = observation.CachedInputTokens
		hasCachedInputTokens = true
		hasSnapshot = true
		observedAt = observation.ObservedAt.UTC()
	}
	daemon.mu.Lock()
	if allowSnapshot && !hasSnapshot {
		if active := daemon.running[key]; active != nil && active.goalUsageObservation != nil {
			observation := *active.goalUsageObservation
			observed = usageFromNativeObservation(observation)
			cachedInputTokens = observation.CachedInputTokens
			hasCachedInputTokens = true
			hasSnapshot = true
			observedAt = observation.ObservedAt.UTC()
		} else if active := daemon.running[key]; active != nil && active.goalUsage != nil {
			observed = *active.goalUsage
			hasSnapshot = true
			cachedInputTokens = active.goalCachedInputTokens
			hasCachedInputTokens = active.goalUsageHasCached
			if !active.goalUsageAt.IsZero() {
				observedAt = active.goalUsageAt.UTC()
			}
		}
	}
	daemon.mu.Unlock()
	if allowSnapshot && result != nil && !hasSnapshot && result.Usage.State != "" {
		observed = result.Usage
		hasSnapshot = result.Usage.State != harness.UsageUnknown
	}

	profile := daemon.config.AgentProfiles[daemon.config.Runtime.AgentProfile]
	provider := strings.TrimSpace(profile.NativeModelProvider)
	if provider == "" {
		provider = "unknown"
	}
	model := strings.TrimSpace(profile.NativeModel)
	if model == "" {
		model = "unknown"
	}
	usage := protocol.Usage{
		SchemaVersion: protocol.UsageSchemaVersion,
		RunID:         key.RunID,
		UsageKey:      nativeGoalUsageKey,
		Provider:      provider,
		Model:         model,
		CostBasis:     protocol.CostUnknown,
		ObservedAt:    formatControlUTCTimestamp(observedAt),
	}
	if hasSnapshot {
		inputTokens := observed.InputTokens
		outputTokens := observed.OutputTokens
		usage.InputTokens = &inputTokens
		usage.OutputTokens = &outputTokens
		if hasCachedInputTokens {
			usage.CachedInputTokens = &cachedInputTokens
		}
		if (observed.State == harness.UsageReported || observed.State == harness.UsageEstimated) && observed.CostMicrousd != "" && protocol.ValidateMicroUSD(observed.CostMicrousd) == nil {
			cost := observed.CostMicrousd
			usage.CostMicrousd = &cost
			if observed.State == harness.UsageReported {
				usage.CostBasis = protocol.CostReported
			} else {
				usage.CostBasis = protocol.CostEstimated
			}
		}
	}

	if usage.UsageID == "" {
		id, idErr := state.NewDaemonInstanceID()
		if idErr != nil {
			return protocol.Usage{}, false, idErr
		}
		usage.UsageID = id
	}
	if allowSnapshot {
		daemon.mu.Lock()
		if active := daemon.running[key]; active != nil {
			if active.nativeFinalUsage != nil {
				usage = cloneNativeUsage(*active.nativeFinalUsage)
			} else {
				reserved := cloneNativeUsage(usage)
				active.nativeFinalUsage = &reserved
			}
		}
		daemon.mu.Unlock()
	}
	return usage, true, nil
}

// Persists the accounting barrier together with an immutable unknown usage body.
func (daemon *daemon) queueNativeUnknownUsageRecovery(key state.RunKey) error {
	usage, shouldQueue, err := daemon.prepareNativeUnknownGoalUsage(key)
	if err != nil || !shouldQueue {
		return err
	}
	if _, err := daemon.store.QueueNativeUsageRecovery(key, usage); err != nil {
		return err
	}
	daemon.signalOutboxFor(key)
	return nil
}

func (daemon *daemon) queueNativeGoalUsageRecord(key state.RunKey, usage protocol.Usage) error {
	if _, err := daemon.store.QueueGoalUsage(key, usage); err != nil {
		return err
	}
	daemon.signalOutboxFor(key)
	return nil
}

func (daemon *daemon) queueNativeGoalUsageSettlement(key state.RunKey, active *runningRun, ownerClaim uint64, result harness.TaskResult, waitErr, closeErr error, usage *protocol.Usage) error {
	daemon.mu.Lock()
	if daemon.running[key] != active || !nativeTerminalOwnedBy(active, ownerClaim) {
		daemon.mu.Unlock()
		return errors.New("native terminal owner changed before usage settlement")
	}
	var admission *protocol.Admission
	if active.nativeFinalAdmission != nil {
		copy := *active.nativeFinalAdmission
		admission = &copy
	} else if active.goalAdmission != nil {
		copy := *active.goalAdmission
		admission = &copy
	}
	commandID := active.nativeCancelCommandID
	terminalObserved := active.nativeCancelTerminalObserved
	cancelRejected := active.nativeCancelRejected
	terminateErr := active.nativeCancelTerminateErr
	daemon.mu.Unlock()

	settlement, err := nativeUsageTerminalRecovery(&result, admission, waitErr, closeErr, commandID, terminalObserved, cancelRejected, terminateErr)
	if err != nil {
		return err
	}
	if usage == nil {
		journal, loadErr := daemon.store.LoadJournal(key)
		if loadErr != nil {
			return loadErr
		}
		if _, ok := nativeUsageRecoveryUsage(journal); !ok {
			return nil
		}
		_, err = daemon.store.MarkNativeUsageRecoverySettlement(key, settlement)
	} else {
		_, err = daemon.store.QueueNativeUsageRecoverySettlement(key, *usage, settlement)
	}
	if err == nil {
		daemon.signalOutboxFor(key)
	}
	return err
}

func canonicalGoalRunID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	for index := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		character := value[index]
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
			return false
		}
	}
	return true
}

type nativeUsageRetryWork struct {
	key          state.RunKey
	active       *runningRun
	ownerClaim   uint64
	result       harness.TaskResult
	waitErr      error
	closeErr     error
	usage        *protocol.Usage
	needsPrepare bool
}

func (daemon *daemon) deferNativeUsageRetry(key state.RunKey, active *runningRun, ownerClaim uint64, result harness.TaskResult, waitErr, closeErr error, usage *protocol.Usage, needsPrepare bool, cause error) {
	now := daemon.now().UTC()
	daemon.mu.Lock()
	if daemon.running[key] != active || !nativeTerminalOwnedBy(active, ownerClaim) || active.nativeUsageFinalized || active.nativeUsageRetryPending || active.nativeUsageRetryInFlight {
		daemon.mu.Unlock()
		return
	}
	finalResult := cloneNativeTaskResult(result)
	active.nativeFinalResult = &finalResult
	active.nativeFinalWaitErr = waitErr
	active.nativeFinalCloseErr = closeErr
	if active.goalAdmission != nil {
		admission := *active.goalAdmission
		active.nativeFinalAdmission = &admission
	}
	if usage != nil {
		finalUsage := cloneNativeUsage(*usage)
		active.nativeFinalUsage = &finalUsage
	}
	active.scheduleUsageRetry(ownerClaim, needsPrepare, now)
	finalAdmission := active.nativeFinalAdmission
	cancelCommandID := active.nativeCancelCommandID
	cancelTerminalObserved := active.nativeCancelTerminalObserved
	cancelRejected := active.nativeCancelRejected
	cancelTerminateErr := active.nativeCancelTerminateErr
	daemon.mu.Unlock()

	var recoveryErr error
	settlement, settlementErr := nativeUsageTerminalRecovery(&finalResult, finalAdmission, waitErr, closeErr, cancelCommandID, cancelTerminalObserved, cancelRejected, cancelTerminateErr)
	if settlementErr != nil {
		recoveryErr = settlementErr
	} else if usage != nil && !needsPrepare {
		if _, err := daemon.store.QueueNativeUsageRecoverySettlement(key, *usage, settlement); err != nil {
			recoveryErr = fmt.Errorf("persist native Goal usage recovery: %w", err)
		} else {
			daemon.signalOutboxFor(key)
		}
	} else if _, err := daemon.store.MarkNativeUsageRecoverySettlement(key, settlement); err != nil {
		recoveryErr = fmt.Errorf("persist native Goal terminal recovery: %w", err)
	}
	retentionErr := daemon.retainUnknownGoalLaunchWorkspaceChecked(key)
	daemon.signalOutboxFor(key)
	if daemon.log != nil {
		daemon.log.Error("queue_native_goal_usage_failed", "run_id", key.RunID, "generation", key.Generation, "error", errors.Join(cause, recoveryErr, retentionErr))
	}
}

func (daemon *daemon) flushPendingNativeUsage(ctx context.Context) {
	now := daemon.now().UTC()
	var retries []nativeUsageRetryWork
	var exhausted []nativeUsageRetryWork
	daemon.mu.Lock()
	for key, active := range daemon.running {
		ownerClaim := active.nativeUsageRetryOwnerClaim
		if !active.nativeUsageRetryPending || active.nativeUsageRetryInFlight || active.nativeFinalResult == nil || !nativeTerminalOwnedBy(active, ownerClaim) {
			continue
		}
		if !active.nativeUsageRetryAt.IsZero() && now.Before(active.nativeUsageRetryAt) {
			continue
		}
		work := nativeUsageRetryWork{
			key:          key,
			active:       active,
			ownerClaim:   ownerClaim,
			result:       cloneNativeTaskResult(*active.nativeFinalResult),
			waitErr:      active.nativeFinalWaitErr,
			closeErr:     active.nativeFinalCloseErr,
			needsPrepare: active.nativeUsageRetryNeedsPrepare,
		}
		if active.nativeFinalUsage != nil {
			usage := cloneNativeUsage(*active.nativeFinalUsage)
			work.usage = &usage
		}
		if !active.startUsageRetryAttempt(now) {
			exhausted = append(exhausted, work)
			continue
		}
		retries = append(retries, work)
	}
	daemon.mu.Unlock()

	for _, work := range exhausted {
		daemon.exhaustNativeUsageRetryOwned(ctx, work.key, work.active, work.ownerClaim, errors.New("native Goal usage persistence retry budget exhausted"))
	}
	for _, work := range retries {
		var usageErr error
		if work.usage != nil && !work.needsPrepare {
			usageErr = daemon.queueNativeGoalUsageSettlement(work.key, work.active, work.ownerClaim, work.result, work.waitErr, work.closeErr, work.usage)
		} else {
			usage, shouldQueue, prepareErr := daemon.prepareNativeGoalUsage(work.key, &work.result)
			usageErr = prepareErr
			if usageErr == nil {
				var usageForSettlement *protocol.Usage
				if shouldQueue {
					daemon.rememberNativeFinalUsage(work.key, work.active, usage)
					usageForSettlement = &usage
				}
				usageErr = daemon.queueNativeGoalUsageSettlement(work.key, work.active, work.ownerClaim, work.result, work.waitErr, work.closeErr, usageForSettlement)
			}
		}
		if usageErr != nil {
			daemon.noteNativeUsageRetryFailure(ctx, work.key, work.active, work.ownerClaim, usageErr)
			continue
		}
		daemon.backgroundWG.Add(1)
		go func(work nativeUsageRetryWork) {
			defer daemon.backgroundWG.Done()
			daemon.completeNativeRunAfterUsageOwned(ctx, work.key, work.active, work.ownerClaim, work.result, work.waitErr, work.closeErr, true)
		}(work)
	}
}

func (daemon *daemon) noteNativeUsageRetryFailure(ctx context.Context, key state.RunKey, active *runningRun, ownerClaim uint64, cause error) {
	now := daemon.now().UTC()
	exhausted := false
	attempt := 0
	daemon.mu.Lock()
	if daemon.running[key] != active || !nativeTerminalOwnedBy(active, ownerClaim) || active.nativeUsageRetryOwnerClaim != ownerClaim || active.nativeUsageFinalized {
		daemon.mu.Unlock()
		return
	}
	attempt, exhausted = active.recordUsageRetryFailure(now)
	daemon.mu.Unlock()

	if exhausted {
		daemon.exhaustNativeUsageRetryOwned(ctx, key, active, ownerClaim, cause)
		return
	}
	retentionErr := daemon.retainUnknownGoalLaunchWorkspaceChecked(key)
	if daemon.log != nil {
		daemon.log.Warn("retry_native_goal_usage_failed", "run_id", key.RunID, "generation", key.Generation, "attempt", attempt, "error", errors.Join(cause, retentionErr))
	}
}

func (daemon *daemon) exhaustNativeUsageRetry(ctx context.Context, key state.RunKey, active *runningRun, cause error) {
	daemon.mu.Lock()
	ownerClaim := uint64(0)
	ownerCurrent := daemon.running[key] == active && active != nil && active.nativeTerminalOwner
	if ownerCurrent {
		ownerClaim = active.nativeTerminalOwnerClaim
	}
	daemon.mu.Unlock()
	if !ownerCurrent {
		var reserved bool
		ownerClaim, reserved = daemon.reserveNativeTerminalClaim(key, active)
		if !reserved {
			return
		}
	}
	daemon.mu.Lock()
	if daemon.running[key] != active || !nativeTerminalOwnedBy(active, ownerClaim) {
		daemon.mu.Unlock()
		return
	}
	active.ownUsageRetry(ownerClaim)
	daemon.mu.Unlock()
	daemon.exhaustNativeUsageRetryOwned(ctx, key, active, ownerClaim, cause)
}

func (daemon *daemon) exhaustNativeUsageRetryOwned(ctx context.Context, key state.RunKey, active *runningRun, ownerClaim uint64, cause error) {
	daemon.mu.Lock()
	if daemon.running[key] != active || !nativeTerminalOwnedBy(active, ownerClaim) || active.nativeUsageRetryOwnerClaim != ownerClaim {
		daemon.mu.Unlock()
		return
	}
	active.exhaustUsageRetryForCleanup()
	cancelCommandID := active.nativeCancelCommandID
	cancelTerminalObserved := active.nativeCancelTerminalObserved
	cancelRejected := cancelTerminalObserved && active.nativeCancelRejected
	cancelTerminateErr := active.nativeCancelTerminateErr
	var finalResult *harness.TaskResult
	if active.nativeFinalResult != nil {
		copy := cloneNativeTaskResult(*active.nativeFinalResult)
		finalResult = &copy
	}
	finalWaitErr := active.nativeFinalWaitErr
	finalCloseErr := active.nativeFinalCloseErr
	var finalAdmission *protocol.Admission
	if active.nativeFinalAdmission != nil {
		copy := *active.nativeFinalAdmission
		finalAdmission = &copy
	}
	cancelOutcome := "failed"
	if cancelRejected {
		cancelOutcome = "rejected"
	}
	var finalUsage *protocol.Usage
	if active.nativeFinalUsage != nil {
		copy := cloneNativeUsage(*active.nativeFinalUsage)
		finalUsage = &copy
	}
	var goalSession *state.GoalSessionKey
	if active.goalSession != nil {
		copy := *active.goalSession
		goalSession = &copy
	}
	daemon.mu.Unlock()

	retentionErr := daemon.retainUnknownGoalLaunchWorkspaceChecked(key)
	if retentionErr != nil {
		// A terminal fallback is unsafe until workspace retention is durable.
		daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, retentionErr))
		return
	}

	// A close failure already marks the session uncertain: any still-open session for another
	// reason needs that recovery barrier durable before the in-memory run is dropped.
	var recoveryErr error
	if goalSession != nil {
		sessionJournal, sessionErr := daemon.store.LoadGoalSession(*goalSession)
		if sessionErr == nil {
			runJournal, loadErr := daemon.store.LoadJournal(key)
			if loadErr == nil {
				runJournal, loadErr = daemon.ensureRetainedGoalSessionStopDelivery(key, sessionJournal, runJournal)
			}
			if loadErr == nil {
				sessionJournal, loadErr = daemon.store.LoadGoalSession(*goalSession)
			}
			if loadErr == nil && !retainedGoalSessionTerminalState(sessionJournal, runJournal) && sessionJournal.SessionState != state.GoalSessionStateClosed && !sessionJournal.NeedsReconciliation() {
				_, loadErr = daemon.store.MarkGoalSessionUncertain(*goalSession, "native Goal usage persistence retry budget exhausted")
			}
			recoveryErr = loadErr
		} else if !state.IsNotFound(sessionErr) {
			recoveryErr = sessionErr
		}
	}
	if recoveryErr != nil {
		daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, retentionErr, recoveryErr))
		return
	}

	if finalUsage == nil {
		usage, shouldQueue, usageErr := daemon.prepareNativeGoalUsage(key, finalResult)
		if usageErr != nil || !shouldQueue {
			if usageErr == nil {
				usageErr = errors.New("native Goal usage recovery body is unavailable")
			}
			daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, usageErr, retentionErr, recoveryErr))
			return
		}
		finalUsage = &usage
		daemon.rememberNativeFinalUsage(key, active, usage)
	}

	// The accounting barrier and immutable receipt become durable together: a failed write keeps
	// the stopped run resident so a retry cannot invent a replacement usage identity.
	settlement, settlementErr := nativeUsageTerminalRecovery(finalResult, finalAdmission, finalWaitErr, finalCloseErr, cancelCommandID, cancelTerminalObserved, cancelRejected, cancelTerminateErr)
	if settlementErr != nil {
		daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, retentionErr, recoveryErr, settlementErr))
		return
	}
	if settlement != nil && settlement.CommandID != "" {
		cancelOutcome = settlement.CommandOutcome
	}
	journal, usageEvidenceErr := daemon.store.QueueNativeUsageRecoverySettlement(key, *finalUsage, settlement)
	if usageEvidenceErr != nil {
		daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, retentionErr, recoveryErr, usageEvidenceErr))
		return
	}
	daemon.signalOutboxFor(key)
	var staleErr error
	if journal.LocalState != "terminal_pending" && journal.LocalState != "cleanup_pending" && journal.LocalState != "stale" {
		_, staleErr = daemon.store.SetLocalState(key, "stale")
	}
	var terminalErr error
	if loaded, loadErr := daemon.store.LoadJournal(key); loadErr == nil {
		if loaded.LocalState == "terminal_pending" || loaded.LocalState == "cleanup_pending" {
			if loaded.TerminalState == "" {
				terminalErr = errors.New("native usage recovery terminal state is missing")
			} else if cancelCommandID != "" && !hasPendingCommandAcknowledgementOutcome(loaded, cancelCommandID, cancelOutcome) && !state.CommandAcknowledgementRetired(loaded) {
				terminalErr = errors.New("native usage recovery terminal is missing its cancellation acknowledgement")
			}
		} else {
			_, terminalErr = daemon.queueNativeUsageRecoveryTerminal(ctx, loaded, cause)
		}
		if terminalErr == nil {
			_, terminalErr = daemon.store.ClearNativeUsageRecoveryRequired(key, *finalUsage)
		}
	} else if !state.IsNotFound(loadErr) {
		terminalErr = loadErr
	}
	if terminalErr != nil {
		daemon.retryNativeUsageRecoveryPersistence(key, active, ownerClaim, errors.Join(cause, retentionErr, staleErr, recoveryErr, terminalErr))
		return
	}
	// All durable recovery markers attempted: do not retain a dead run in daemon.running —
	// renewal and command admission are disabled; restart must not be needed to release it.
	daemon.releaseRun(key)
	if daemon.log != nil {
		daemon.log.Error("native_goal_usage_retry_exhausted", "run_id", key.RunID, "generation", key.Generation, "error", errors.Join(cause, retentionErr, staleErr, recoveryErr, terminalErr))
	}
}

func nativeUsageRetryDelay(attempt int) time.Duration {
	delay := minimumInterval
	for index := 1; index < attempt && delay < retryMaximum; index++ {
		delay = nextRetryDelay(delay)
	}
	return delay
}

func (daemon *daemon) rememberNativeFinalUsage(key state.RunKey, active *runningRun, usage protocol.Usage) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if daemon.running[key] != active {
		return
	}
	active.rememberFinalUsage(usage)
}

func cloneNativeUsage(usage protocol.Usage) protocol.Usage {
	copy := usage
	if usage.InputTokens != nil {
		value := *usage.InputTokens
		copy.InputTokens = &value
	}
	if usage.OutputTokens != nil {
		value := *usage.OutputTokens
		copy.OutputTokens = &value
	}
	if usage.CachedInputTokens != nil {
		value := *usage.CachedInputTokens
		copy.CachedInputTokens = &value
	}
	if usage.CostMicrousd != nil {
		value := *usage.CostMicrousd
		copy.CostMicrousd = &value
	}
	if usage.PriceVersion != nil {
		value := *usage.PriceVersion
		copy.PriceVersion = &value
	}
	if usage.SupersedesID != nil {
		value := *usage.SupersedesID
		copy.SupersedesID = &value
	}
	return copy
}

func cloneNativeTaskResult(result harness.TaskResult) harness.TaskResult {
	copy := result
	if result.Semantic != nil {
		semantic := *result.Semantic
		semantic.EvidenceRefs = slices.Clone(result.Semantic.EvidenceRefs)
		semantic.Diagnostics = slices.Clone(result.Semantic.Diagnostics)
		if result.Semantic.Blocker != nil {
			blocker := *result.Semantic.Blocker
			blocker.WorkItemIDs = slices.Clone(result.Semantic.Blocker.WorkItemIDs)
			semantic.Blocker = &blocker
		}
		if result.Semantic.ProposedNextAction != nil {
			action := *result.Semantic.ProposedNextAction
			if result.Semantic.ProposedNextAction.Blocker != nil {
				blocker := *result.Semantic.ProposedNextAction.Blocker
				blocker.WorkItemIDs = slices.Clone(result.Semantic.ProposedNextAction.Blocker.WorkItemIDs)
				action.Blocker = &blocker
			}
			semantic.ProposedNextAction = &action
		}
		if result.Semantic.Proposal != nil {
			proposal := append(json.RawMessage(nil), (*result.Semantic.Proposal)...)
			semantic.Proposal = &proposal
		}
		for index := range semantic.Diagnostics {
			if result.Semantic.Diagnostics[index].Severity != nil {
				severity := *result.Semantic.Diagnostics[index].Severity
				semantic.Diagnostics[index].Severity = &severity
			}
		}
		copy.Semantic = &semantic
	}
	if result.Reason != nil {
		reason := *result.Reason
		copy.Reason = &reason
	}
	return copy
}

func nativeProcessOutputFailure(result execution.Result) error {
	var failures []error
	if result.OutputTruncated {
		failures = append(failures, errors.New("native process output was truncated"))
	}
	if result.SinkError != nil {
		failures = append(failures, fmt.Errorf("collect native process output: %w", result.SinkError))
	}
	if result.OutputError != nil {
		failures = append(failures, fmt.Errorf("read native process output: %w", result.OutputError))
	}
	return errors.Join(failures...)
}

func nativeUsageTerminalRecovery(result *harness.TaskResult, admission *protocol.Admission, waitErr, closeErr error, commandID string, terminalObserved, cancelRejected bool, terminateErr error) (*state.NativeUsageTerminalRecovery, error) {
	if result == nil {
		return nil, nil
	}
	stateName := ""
	var payload any
	outcome := ""
	switch {
	case commandID == "":
		stateName, payload = nativeTerminalPayload(*result, admission, waitErr, closeErr)
	case terminalObserved:
		stateName, payload = nativeTerminalPayload(*result, admission, waitErr, closeErr)
		outcome = "failed"
		if cancelRejected {
			outcome = "rejected"
		}
	case nativeProcessOutputFailure(result.Process) != nil:
		stateName, payload = nativeTerminalPayload(*result, admission, waitErr, closeErr)
		outcome = "applied"
		if terminateErr != nil {
			outcome = "failed"
		}
	case terminateErr != nil:
		stateName = "failed"
		payload = map[string]string{
			"stage":   "cancel_native",
			"reason":  string(canonicalTaskResultReason(terminateErr, nil, protocol.TaskResultReasonUnknownOutcome)),
			"summary": "native cancellation failed after durable stop",
			"error":   durableErrorText(terminateErr),
		}
		outcome = "failed"
	default:
		stateName = "cancelled"
		payload = map[string]any{}
		outcome = "applied"
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &state.NativeUsageTerminalRecovery{State: stateName, Payload: encoded, CommandID: commandID, CommandOutcome: outcome}, nil
}
