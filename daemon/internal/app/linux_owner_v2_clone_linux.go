//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
)

type linuxCloneJournalCallbacks struct {
	Reserve          func(authority.LinuxCloneIntent) error
	BindSeed         func(authority.LinuxCloneIntent, authority.LinuxCloneSeedReceipt) error
	CheckoutReady    func(authority.LinuxCloneIntent, authority.LinuxCloneCheckoutReceipt) error
	ReservePromotion func(authority.LinuxCloneIntent, authority.LinuxClonePromotionIntent) error
	RecordPromotion  func(authority.LinuxCloneIntent, authority.LinuxClonePromotionIntent, authority.LinuxClonePromotionReceipt) error
}

func (daemon *daemon) linuxCloneJournalCallbacks(key state.RunKey, fence protocol.Fence) linuxCloneJournalCallbacks {
	store := daemon.store
	mutate := func(stage string, write func() (state.RunJournal, error), matches func(state.RunJournal) bool) error {
		return daemon.persistLinuxV2Mutation(store, key, fence, stage, write, matches)
	}
	return linuxCloneJournalCallbacks{
		Reserve: func(intent authority.LinuxCloneIntent) error {
			intent = intent.Clone()
			return daemon.persistLinuxV2AdmissionMutation(store, key, fence, "reserve standalone clone intent", func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error) {
				return store.ReserveLinuxCloneIntent(key, fence, intent, liveOwners)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.WorkspacePath == intent.Target && journal.WorkspaceBindingKey == intent.BindingKey &&
					journal.WorkspaceRecoveryRequired
			})
		},
		BindSeed: func(intent authority.LinuxCloneIntent, receipt authority.LinuxCloneSeedReceipt) error {
			intent, receipt = intent.Clone(), receipt.Clone()
			return mutate("bind immutable A-owned clone seed", func() (state.RunJournal, error) {
				return store.BindLinuxCloneSeed(key, fence, intent, receipt)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.LinuxCloneSeedReceipt != nil && journal.LinuxCloneSeedReceipt.Equal(receipt) &&
					journal.WorkspacePath == intent.Target && journal.WorkspaceBindingKey == intent.BindingKey
			})
		},
		CheckoutReady: func(intent authority.LinuxCloneIntent, receipt authority.LinuxCloneCheckoutReceipt) error {
			intent, receipt = intent.Clone(), receipt.Clone()
			return mutate("record B-owned clone checkout receipt", func() (state.RunJournal, error) {
				return store.RecordLinuxCloneCheckoutReady(key, fence, intent, receipt)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.LinuxCloneSeedReceipt != nil && journal.LinuxCloneCheckoutReceipt != nil &&
					journal.LinuxCloneCheckoutReceipt.Equal(receipt) &&
					journal.WorkspacePath == intent.Target && journal.WorkspaceBindingKey == intent.BindingKey
			})
		},
		ReservePromotion: func(intent authority.LinuxCloneIntent, candidate authority.LinuxClonePromotionIntent) error {
			intent, candidate = intent.Clone(), candidate.Clone()
			if candidate.Validate() != nil || candidate.ResourceID != intent.ResourceID || len(candidate.Commit) != len(intent.BaseCommit) {
				return errors.New("Linux clone promotion candidate differs from its exact reserved resource or object format")
			}
			return mutate("reserve exact Linux clone promotion intent", func() (state.RunJournal, error) {
				return store.ReserveLinuxClonePromotion(key, fence, intent, candidate)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.LinuxCloneSeedReceipt != nil && journal.LinuxCloneCheckoutReceipt != nil &&
					journal.LinuxClonePromotionIntent != nil && journal.LinuxClonePromotionIntent.Equal(candidate) &&
					(journal.LinuxClonePromotionReceipt == nil ||
						linuxClonePromotionReceiptMatchesIntent(key, candidate, *journal.LinuxClonePromotionReceipt)) &&
					journal.WorkspacePath == intent.Target &&
					journal.WorkspaceBindingKey == intent.BindingKey && linuxClonePromotionStopProven(journal)
			})
		},
		RecordPromotion: func(intent authority.LinuxCloneIntent, candidate authority.LinuxClonePromotionIntent, receipt authority.LinuxClonePromotionReceipt) error {
			intent, candidate, receipt = intent.Clone(), candidate.Clone(), receipt.Clone()
			return mutate("record A-validated clone promotion", func() (state.RunJournal, error) {
				return store.RecordLinuxClonePromotion(key, fence, intent, candidate, receipt)
			}, func(journal state.RunJournal) bool {
				return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(intent) &&
					journal.LinuxCloneSeedReceipt != nil && journal.LinuxCloneCheckoutReceipt != nil &&
					journal.LinuxClonePromotionIntent != nil && journal.LinuxClonePromotionIntent.Equal(candidate) &&
					journal.LinuxClonePromotionReceipt != nil && journal.LinuxClonePromotionReceipt.Equal(receipt) &&
					journal.WorkspacePath == intent.Target && journal.WorkspaceBindingKey == intent.BindingKey &&
					linuxClonePromotionStopProven(journal)
			})
		},
	}
}

func (daemon *daemon) prepareLinuxV2CloneRun(
	ctx context.Context,
	key state.RunKey,
	fence protocol.Fence,
	admission protocol.Admission,
) (*linuxCloneRun, string, error) {
	if ctx == nil || key.RunID == "" || key.Generation <= 0 || fence.Generation != key.Generation {
		return nil, "", errors.New("Linux clone preparation lacks the exact RunKey, claim fence, or context")
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if admission.SessionMode == protocol.SessionModeResume {
		return nil, "", errors.New("Linux clone preparation cannot reuse a prior RunKey target without a separately fenced reuse grant")
	}
	cloneWorkspace, ok := daemon.workspace.(linuxV2CloneWorkspace)
	if !ok {
		return nil, "", errors.New("workspace service does not implement the B-owned git_clone_v2 contract")
	}
	runRef := workspace.RunRef{RunID: key.RunID, Generation: key.Generation}
	intent, err := cloneWorkspace.PlanLinuxCloneIntent(daemon.config.Runtime.Workspace, runRef, admission.Subject)
	if err != nil {
		return nil, "", fmt.Errorf("plan exact Linux clone intent: %w", err)
	}
	if err := intent.Validate(); err != nil || intent.RunID != key.RunID || intent.Generation != key.Generation ||
		intent.BindingKey != daemon.config.Runtime.Workspace || intent.ResourceID != admission.Subject.ResourceID ||
		intent.BaseCommit != admission.Subject.Commit || intent.BaseTreeDigest != admission.Subject.TreeDigest {
		return nil, "", fmt.Errorf("planned Linux clone intent differs from the exact RunKey, binding, or admitted Subject: %w", appErrorOr(err, "identity differs"))
	}
	unlockCloneOperation := daemon.lockLinuxCloneOperation(key)
	cloneOperationLocked := true
	releaseCloneOperation := func() {
		if cloneOperationLocked {
			cloneOperationLocked = false
			unlockCloneOperation()
		}
	}
	defer releaseCloneOperation()
	abortAfterPreparationFailure := func(cause error) error {
		if errors.Is(cause, workspace.ErrLinuxCloneProcessUnresolved) {
			daemon.rememberWorkspaceRetention(key)
			journal, loadErr := daemon.store.LoadJournal(key)
			if loadErr != nil {
				retainErr := daemon.persistLinuxV2Mutation(daemon.store, key, fence, "retain unresolved Linux clone Git process", func() (state.RunJournal, error) {
					return daemon.store.RetainWorkspace(key)
				}, func(current state.RunJournal) bool {
					return current.LinuxCloneIntent != nil && current.LinuxCloneIntent.Equal(intent) &&
						current.LinuxClonePromotionReceipt == nil && current.RetainWorkspace
				})
				releaseCloneOperation()
				return errors.Join(cause, fmt.Errorf("read unresolved Linux clone RunJournal: %w", loadErr), retainErr)
			}
			if journal.LinuxCloneIntent == nil || !journal.LinuxCloneIntent.Equal(intent) {
				releaseCloneOperation()
				return cause
			}
			var seed *authority.LinuxCloneSeedReceipt
			if journal.LinuxCloneSeedReceipt != nil {
				copy := journal.LinuxCloneSeedReceipt.Clone()
				seed = &copy
			}
			retainErr := daemon.retainLinuxCloneAbortUncertainty(key, fence, intent, seed,
				fmt.Errorf("A-owned Git process-group stop remains unresolved; no clone fence or cleanup was attempted: %w", cause))
			releaseCloneOperation()
			return retainErr
		}
		journal, loadErr := daemon.store.LoadJournal(key)
		if loadErr != nil {
			releaseCloneOperation()
			return errors.Join(cause, fmt.Errorf("read Linux clone reservation after preparation failure: %w", loadErr))
		}
		if journal.LinuxCloneIntent == nil || !journal.LinuxCloneIntent.Equal(intent) {
			releaseCloneOperation()
			return cause
		}
		abortContext, cancel := daemon.cleanupContext(context.WithoutCancel(ctx))
		abortErr := daemon.abortLinuxV2CloneBeforeCheckoutLocked(abortContext, key, fence, intent)
		cancel()
		releaseCloneOperation()
		if abortErr != nil {
			return errors.Join(cause, fmt.Errorf("abort exact pre-checkout Linux clone after preparation failure: %w", abortErr))
		}
		return cause
	}
	journalCallbacks := daemon.linuxCloneJournalCallbacks(key, fence)
	if err := journalCallbacks.Reserve(intent); err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("durably reserve exact Linux clone intent before Git effects: %w", err))
	}
	seed, err := cloneWorkspace.PrepareLinuxCloneSeed(ctx, intent)
	if err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("prepare A-owned Linux clone seed after durable reservation: %w", err))
	}
	if err := seed.Validate(); err != nil || seed.BaseCommit != intent.BaseCommit {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("Linux clone seed receipt differs from its reserved base: %w", appErrorOr(err, "base commit differs")))
	}
	if err := journalCallbacks.BindSeed(intent, seed); err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("durably bind exact A-owned Linux clone seed: %w", err))
	}
	grant := authority.LinuxCloneGrant{Intent: intent.Clone(), Seed: seed.Clone()}
	if err := grant.Validate(); err != nil {
		return nil, "", fmt.Errorf("validate durable Linux clone grant: %w", err)
	}
	if _, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, nil); err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("read back exact reserved Linux clone grant: %w", err))
	}
	prepared, err := cloneWorkspace.PrepareLinuxClone(ctx, grant)
	if err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("prepare A-only Linux clone workspace metadata: %w", err))
	}
	if prepared.Path != intent.Target || prepared.BindingKey != intent.BindingKey || prepared.Run != runRef {
		return nil, "", abortAfterPreparationFailure(errors.New("prepared Linux clone workspace differs from the exact reserved B target"))
	}
	fingerprint, err := workspaceFingerprint(ctx, prepared)
	if err != nil {
		return nil, "", abortAfterPreparationFailure(fmt.Errorf("fingerprint A-prepared Linux clone grant: %w", err))
	}
	return &linuxCloneRun{workspace: cloneWorkspace, grant: grant, prepared: prepared}, fingerprint, nil
}

func (daemon *daemon) installLinuxCloneRun(key state.RunKey, cloneRun *linuxCloneRun) error {
	if cloneRun == nil || cloneRun.workspace == nil {
		return errors.New("Linux clone run is incomplete")
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	active := daemon.running[key]
	if active == nil {
		// Focused unit callers may not install a runningRun. Production
		// assignments do; the callbacks still capture this exact run value.
		return nil
	}
	if active.linuxClone != nil && active.linuxClone != cloneRun {
		return errors.New("RunKey already has a different Linux clone owner")
	}
	active.linuxClone = cloneRun
	return nil
}

func (daemon *daemon) lockLinuxCloneOperation(key state.RunKey) func() {
	if daemon == nil {
		return func() {}
	}
	for {
		daemon.mu.Lock()
		active := daemon.running[key]
		daemon.mu.Unlock()
		if active == nil {
			return func() {}
		}
		active.linuxCloneOperationMu.Lock()
		daemon.mu.Lock()
		stillOwned := daemon.running[key] == active
		daemon.mu.Unlock()
		if stillOwned {
			return active.linuxCloneOperationMu.Unlock
		}
		active.linuxCloneOperationMu.Unlock()
	}
}

func (daemon *daemon) installLinuxCloneRunnerCallbacks(
	key state.RunKey,
	fence protocol.Fence,
	admission protocol.Admission,
	cloneRun *linuxCloneRun,
	callbacks *execution.LinuxV2JournalCallbacks,
) error {
	if callbacks == nil || cloneRun == nil || cloneRun.workspace == nil || cloneRun.grant.Validate() != nil ||
		cloneRun.grant.Intent.RunID != key.RunID || cloneRun.grant.Intent.Generation != key.Generation ||
		cloneRun.grant.Intent.ResourceID != admission.Subject.ResourceID ||
		cloneRun.grant.Intent.BaseCommit != admission.Subject.Commit || cloneRun.grant.Intent.BaseTreeDigest != admission.Subject.TreeDigest ||
		admission.SessionMode == protocol.SessionModeResume {
		return errors.New("Linux clone Runner callbacks do not match the exact non-resume RunKey and admitted Subject")
	}
	if callbacks.RecordLinuxCloneCheckoutReady != nil || callbacks.LinuxCloneProposedCommit != nil ||
		callbacks.RetainUnpromotedLinuxClone != nil || callbacks.PromoteLinuxClone != nil ||
		callbacks.RecordLinuxClonePromotion != nil || callbacks.FinalizeNoCheckoutLinuxCloneAfterRetirement != nil {
		return errors.New("Linux clone callbacks must be supplied only by the App-owned exact journal boundary")
	}
	journalCallbacks := daemon.linuxCloneJournalCallbacks(key, fence)
	grant := cloneRun.grant.Clone()
	callbacks.RecordLinuxCloneCheckoutReady = func(receipt authority.LinuxCloneCheckoutReceipt) error {
		if err := cloneRun.workspace.ValidateLinuxCloneCheckout(grant, receipt); err != nil {
			return fmt.Errorf("validate exact B-owned Linux clone checkout before journaling READY: %w", err)
		}
		if err := journalCallbacks.CheckoutReady(grant.Intent, receipt); err != nil {
			return err
		}
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, &receipt)
		if err != nil {
			return fmt.Errorf("verify durable B-owned Linux clone checkout receipt: %w", err)
		}
		if journal.LinuxCloneCheckoutReceipt == nil || !journal.LinuxCloneCheckoutReceipt.Equal(receipt) {
			return errors.New("Linux clone READY receipt readback differs from the exact gate observation")
		}
		cloneRun.mu.Lock()
		defer cloneRun.mu.Unlock()
		if cloneRun.checkout != nil && !cloneRun.checkout.Equal(receipt) {
			return errors.New("Linux clone checkout callback attempted to replace the durable receipt")
		}
		copy := receipt.Clone()
		cloneRun.checkout = &copy
		return nil
	}
	callbacks.LinuxCloneProposedCommit = func(ctx context.Context, outcome execution.LinuxCloneRunOutcome) (string, bool, error) {
		if ctx == nil {
			return "", false, errors.New("Linux clone proposed-commit context is nil")
		}
		cloneRun.mu.Lock()
		cloneRun.promotionEligible = false
		cloneRun.mu.Unlock()
		if !outcome.PromotionEligible() || ctx.Err() != nil {
			return "", false, nil
		}
		cloneRun.mu.Lock()
		var taskResult *protocol.TaskResult
		var checkout *authority.LinuxCloneCheckoutReceipt
		if cloneRun.taskResult != nil {
			copy := *cloneRun.taskResult
			taskResult = &copy
		}
		if cloneRun.checkout != nil {
			copy := cloneRun.checkout.Clone()
			checkout = &copy
		}
		cloneRun.mu.Unlock()
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, checkout)
		if err != nil {
			return "", false, fmt.Errorf("read exact persisted Linux clone grant and checkout: %w", err)
		}
		if journal.LinuxClonePromotionReceipt != nil {
			return "", false, errors.New("Linux clone already has an A-promotion receipt before candidate selection")
		}
		if taskResult == nil {
			return "", false, nil
		}
		if err := taskResult.Validate(); err != nil {
			return "", false, fmt.Errorf("validate persisted Linux clone TaskResult: %w", err)
		}
		if err := protocol.ValidateTaskResultForAdmission(admission, *taskResult); err != nil {
			return "", false, fmt.Errorf("validate persisted Linux clone TaskResult for admission: %w", err)
		}
		if taskResult.Kind != protocol.TaskResultCandidateCompletion {
			if taskResult.Subject != admission.Subject {
				return "", false, errors.New("non-candidate Linux clone TaskResult differs from the admitted Subject")
			}
			if journal.LinuxClonePromotionIntent != nil {
				return "", false, errors.New("Linux clone has a durable promotion intent for a different TaskResult")
			}
			return "", false, nil
		}
		if taskResult.Subject.ResourceID != grant.Intent.ResourceID {
			return "", false, errors.New("Linux clone candidate ResourceID differs from the reserved source")
		}
		if intent := journal.LinuxClonePromotionIntent; intent != nil &&
			(intent.ResourceID != taskResult.Subject.ResourceID || intent.Commit != taskResult.Subject.Commit || intent.TreeDigest != taskResult.Subject.TreeDigest) {
			return "", false, errors.New("Linux clone candidate differs from its immutable promotion intent")
		}
		if checkout == nil {
			return "", false, nil
		}
		cloneRun.mu.Lock()
		cloneRun.promotionEligible = true
		cloneRun.mu.Unlock()
		return taskResult.Subject.Commit, true, nil
	}
	callbacks.RetainUnpromotedLinuxClone = func(ctx context.Context) error {
		if ctx == nil {
			return errors.New("Linux clone retention context is nil")
		}
		cloneRun.mu.Lock()
		cloneRun.promotionEligible = false
		var cachedCheckout *authority.LinuxCloneCheckoutReceipt
		if cloneRun.checkout != nil {
			copy := cloneRun.checkout.Clone()
			cachedCheckout = &copy
		}
		cloneRun.mu.Unlock()
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, nil)
		if err != nil {
			return fmt.Errorf("verify exact Linux clone before retaining unpromoted target: %w", err)
		}
		if journal.LinuxClonePromotionReceipt != nil {
			return errors.New("Linux clone retention cannot replace a durable promotion receipt")
		}
		if journal.LinuxClonePromotionIntent != nil {
			return errors.New("Linux clone with a durable promotion intent cannot be retained as unpromoted")
		}
		var checkout *authority.LinuxCloneCheckoutReceipt
		if journal.LinuxCloneCheckoutReceipt != nil {
			copy := journal.LinuxCloneCheckoutReceipt.Clone()
			checkout = &copy
		}
		if cachedCheckout != nil && (checkout == nil || !cachedCheckout.Equal(*checkout)) {
			return errors.New("Linux clone retention checkout differs from the Store-bound receipt")
		}
		daemon.rememberWorkspaceRetention(key)
		return daemon.persistLinuxV2Mutation(daemon.store, key, fence, "retain unpromoted Linux clone", func() (state.RunJournal, error) {
			return daemon.store.RetainWorkspace(key)
		}, func(journal state.RunJournal) bool {
			checkoutMatches := sameOptionalEqual(journal.LinuxCloneCheckoutReceipt, checkout)
			return journal.LinuxCloneIntent != nil && journal.LinuxCloneIntent.Equal(grant.Intent) &&
				journal.LinuxCloneSeedReceipt != nil && journal.LinuxCloneSeedReceipt.Equal(grant.Seed) &&
				checkoutMatches && journal.LinuxClonePromotionIntent == nil &&
				journal.LinuxClonePromotionReceipt == nil && journal.RetainWorkspace
		})
	}
	callbacks.PromoteLinuxClone = func(
		ctx context.Context,
		callbackGrant authority.LinuxCloneGrant,
		checkout authority.LinuxCloneCheckoutReceipt,
		commit string,
		stopReceipt authority.StopReceipt,
		release platform.LinuxCgroupV2Release,
	) (authority.LinuxClonePromotionReceipt, error) {
		if ctx == nil {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion context is nil")
		}
		unlockCloneOperation := daemon.lockLinuxCloneOperation(key)
		defer unlockCloneOperation()
		if err := ctx.Err(); err != nil {
			return authority.LinuxClonePromotionReceipt{}, err
		}
		if !callbackGrant.Equal(grant) {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion callback changed its exact grant")
		}
		cloneRun.mu.Lock()
		var taskResult *protocol.TaskResult
		var durableCheckout *authority.LinuxCloneCheckoutReceipt
		promotionEligible := cloneRun.promotionEligible
		if cloneRun.taskResult != nil {
			copy := *cloneRun.taskResult
			taskResult = &copy
		}
		if cloneRun.checkout != nil {
			copy := cloneRun.checkout.Clone()
			durableCheckout = &copy
		}
		cloneRun.mu.Unlock()
		if !promotionEligible || taskResult == nil || taskResult.Kind != protocol.TaskResultCandidateCompletion || durableCheckout == nil ||
			!durableCheckout.Equal(checkout) || taskResult.Subject.Commit != commit || taskResult.Subject.ResourceID != grant.Intent.ResourceID {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion differs from the exact persisted candidate and checkout")
		}
		promotionIntent := authority.LinuxClonePromotionIntent{
			Version: authority.LinuxCloneVersion, ResourceID: taskResult.Subject.ResourceID,
			Commit: taskResult.Subject.Commit, TreeDigest: taskResult.Subject.TreeDigest,
		}
		if err := promotionIntent.Validate(); err != nil || promotionIntent.ResourceID != grant.Intent.ResourceID ||
			len(promotionIntent.Commit) != len(grant.Intent.BaseCommit) {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("Linux clone promotion candidate is invalid for its exact resource and object format: %w", appErrorOr(err, "candidate identity differs"))
		}
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, &checkout)
		if err != nil {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("read exact Linux clone state before promotion: %w", err)
		}
		if !linuxCloneDurableStopReady(journal) || journal.ContainmentAuthority == nil ||
			journal.ContainmentAuthority.StopReceipt == nil || !journal.ContainmentAuthority.StopReceipt.Equal(stopReceipt) ||
			!stopReceipt.ValidFor(*journal.ContainmentAuthority) || journal.ContainmentCgroup == nil ||
			journal.ContainmentCgroupReleaseProof != nil {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion lacks the exact durable v2 stop receipt")
		}
		releaseProof, issued := release.Snapshot()
		if !issued || releaseProof.Validate() != nil || !releaseProof.ValidForSupervisor(*journal.ContainmentAuthority) ||
			releaseProof.StopReceipt == nil || !releaseProof.StopReceipt.Equal(stopReceipt) {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion lacks the matching opaque physical-removal release")
		}
		if err := journalCallbacks.ReservePromotion(grant.Intent, promotionIntent); err != nil {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("durably reserve exact Linux clone promotion intent before A Git effects: %w", err)
		}
		journal, err = daemon.loadLinuxCloneRunJournal(key, fence, grant, &checkout)
		if err != nil || journal.LinuxClonePromotionIntent == nil || !journal.LinuxClonePromotionIntent.Equal(promotionIntent) ||
			!linuxClonePromotionStopProven(journal) {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("read back exact Linux clone promotion intent before A Git effects: %w", appErrorOr(err, "intent or physical-stop proof is missing"))
		}
		var promotion authority.LinuxClonePromotionReceipt
		err = daemon.withLinuxV2EffectReadyTarget(ctx, key, fence, func() error {
			var promoteErr error
			promotion, promoteErr = cloneRun.workspace.PromoteLinuxClone(ctx, grant, checkout.Clone(), promotionIntent, release)
			return promoteErr
		})
		if err != nil {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("promote validated stopped Linux clone candidate: %w", err)
		}
		expectedRef, err := authority.LinuxClonePromotionRef(key.RunID, key.Generation)
		if err != nil || promotion.Validate() != nil || promotion.Ref != expectedRef || promotion.Commit != promotionIntent.Commit ||
			promotion.TreeDigest != promotionIntent.TreeDigest {
			return authority.LinuxClonePromotionReceipt{}, fmt.Errorf("A-validated Linux clone promotion receipt differs from the proposed candidate: %w", appErrorOr(err, "receipt identity differs"))
		}
		cloneRun.mu.Lock()
		defer cloneRun.mu.Unlock()
		if cloneRun.promotionIntent != nil && !cloneRun.promotionIntent.Equal(promotionIntent) {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion callback attempted to replace its immutable intent")
		}
		if cloneRun.promotion != nil && !cloneRun.promotion.Equal(promotion) {
			return authority.LinuxClonePromotionReceipt{}, errors.New("Linux clone promotion callback attempted to replace its exact receipt")
		}
		intentCopy := promotionIntent.Clone()
		copy := promotion.Clone()
		cloneRun.promotionIntent = &intentCopy
		cloneRun.promotion = &copy
		return promotion, nil
	}
	callbacks.RecordLinuxClonePromotion = func(receipt authority.LinuxClonePromotionReceipt) error {
		unlockCloneOperation := daemon.lockLinuxCloneOperation(key)
		defer unlockCloneOperation()
		cloneRun.mu.Lock()
		var expectedIntent *authority.LinuxClonePromotionIntent
		if cloneRun.promotionIntent != nil {
			copy := cloneRun.promotionIntent.Clone()
			expectedIntent = &copy
		}
		var expected *authority.LinuxClonePromotionReceipt
		if cloneRun.promotion != nil {
			copy := cloneRun.promotion.Clone()
			expected = &copy
		}
		var checkout *authority.LinuxCloneCheckoutReceipt
		if cloneRun.checkout != nil {
			copy := cloneRun.checkout.Clone()
			checkout = &copy
		}
		cloneRun.mu.Unlock()
		if expectedIntent == nil || expected == nil || checkout == nil || !expected.Equal(receipt) ||
			receipt.Commit != expectedIntent.Commit || receipt.TreeDigest != expectedIntent.TreeDigest {
			return errors.New("Linux clone promotion receipt was not produced by its exact durable stopped-target intent")
		}
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, checkout)
		if err != nil {
			return fmt.Errorf("read exact Linux clone journal before promotion receipt: %w", err)
		}
		if journal.LinuxClonePromotionIntent == nil || !journal.LinuxClonePromotionIntent.Equal(*expectedIntent) ||
			!linuxClonePromotionStopProven(journal) {
			return errors.New("Linux clone promotion receipt lacks its exact durable intent or physical-stop proof")
		}
		if err := journalCallbacks.RecordPromotion(grant.Intent, *expectedIntent, receipt); err != nil {
			return err
		}
		journal, err = daemon.loadLinuxCloneRunJournal(key, fence, grant, checkout)
		if err != nil || journal.LinuxClonePromotionIntent == nil || !journal.LinuxClonePromotionIntent.Equal(*expectedIntent) ||
			journal.LinuxClonePromotionReceipt == nil || !journal.LinuxClonePromotionReceipt.Equal(receipt) {
			return errors.Join(errors.New("durable Linux clone promotion receipt readback differs"), err)
		}
		return nil
	}
	callbacks.FinalizeNoCheckoutLinuxCloneAfterRetirement = func(
		ctx context.Context,
		intent authority.LinuxCloneIntent,
		seed *authority.LinuxCloneSeedReceipt,
		preGate *authority.LinuxCgroupPreGateReleaseProof,
		cgroupAbort *authority.LinuxCgroupReservationAbortProof,
	) error {
		if ctx == nil {
			return errors.New("Linux clone post-retirement finalization context is nil")
		}
		if !intent.Equal(grant.Intent) || seed == nil || !seed.Equal(grant.Seed) ||
			(preGate != nil && cgroupAbort != nil) {
			return errors.New("Linux clone post-retirement callback differs from its exact reserved grant or proof variant")
		}
		return daemon.abortLinuxV2CloneAfterRetirement(ctx, key, fence, grant.Intent, seed, preGate, cgroupAbort)
	}
	return nil
}

func (daemon *daemon) loadLinuxCloneRunJournal(
	key state.RunKey,
	fence protocol.Fence,
	grant authority.LinuxCloneGrant,
	checkout *authority.LinuxCloneCheckoutReceipt,
) (state.RunJournal, error) {
	if daemon == nil || daemon.store == nil || grant.Validate() != nil {
		return state.RunJournal{}, errors.New("Linux clone Store readback is incomplete")
	}
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		return state.RunJournal{}, err
	}
	if !linuxV2JournalMatchesFence(journal, key, fence) || journal.LinuxCloneIntent == nil ||
		!journal.LinuxCloneIntent.Equal(grant.Intent) || journal.LinuxCloneSeedReceipt == nil ||
		!journal.LinuxCloneSeedReceipt.Equal(grant.Seed) || journal.WorkspacePath != grant.Intent.Target ||
		journal.WorkspaceBindingKey != grant.Intent.BindingKey {
		return state.RunJournal{}, errors.New("Linux clone RunJournal differs from the exact RunKey, fence, grant, or target")
	}
	if checkout != nil && (journal.LinuxCloneCheckoutReceipt == nil || !journal.LinuxCloneCheckoutReceipt.Equal(*checkout)) {
		return state.RunJournal{}, errors.New("Linux clone RunJournal lacks the exact B-owned checkout receipt")
	}
	return journal, nil
}

// reconcileLinuxClonePromotion finishes only a promotion whose exact candidate
// was durably reserved before the A-owned ref effect. An existing release
// tombstone authorizes read-only A-ref reconciliation after restart; creating a
// missing ref still passes the current exact target lease/lifecycle gate and
// never reconstructs a platform capability.
func (daemon *daemon) reconcileLinuxClonePromotion(
	ctx context.Context,
	expected state.RunJournal,
	release platform.LinuxCgroupV2Release,
) error {
	if ctx == nil || daemon == nil || daemon.store == nil {
		return errors.New("Linux clone promotion reconciliation is incomplete")
	}
	unlockCloneOperation := daemon.lockLinuxCloneOperation(expected.Key())
	defer unlockCloneOperation()
	if expected.LinuxClonePromotionIntent == nil {
		if expected.LinuxClonePromotionReceipt != nil {
			return errors.New("Linux clone promotion receipt has no durable promotion intent")
		}
		return nil
	}
	key := expected.Key()
	fence := linuxV2FenceFromJournal(expected)
	if !linuxV2JournalMatchesFence(expected, key, fence) || expected.LinuxCloneIntent == nil ||
		expected.LinuxCloneSeedReceipt == nil || expected.LinuxCloneCheckoutReceipt == nil {
		return errors.New("Linux clone promotion recovery lacks the exact RunKey, fence, grant, or checkout")
	}
	intent := expected.LinuxCloneIntent.Clone()
	candidate := expected.LinuxClonePromotionIntent.Clone()
	if candidate.Validate() != nil || candidate.ResourceID != intent.ResourceID || len(candidate.Commit) != len(intent.BaseCommit) {
		return errors.New("Linux clone promotion recovery intent differs from the exact clone base")
	}
	journal, err := daemon.store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("reload Linux clone promotion RunJournal: %w", err)
	}
	if !linuxV2JournalMatchesFence(journal, key, fence) || journal.LinuxCloneIntent == nil ||
		!journal.LinuxCloneIntent.Equal(intent) || journal.LinuxClonePromotionIntent == nil ||
		!journal.LinuxClonePromotionIntent.Equal(candidate) || journal.LinuxCloneSeedReceipt == nil ||
		!journal.LinuxCloneSeedReceipt.Equal(*expected.LinuxCloneSeedReceipt) || journal.LinuxCloneCheckoutReceipt == nil ||
		!journal.LinuxCloneCheckoutReceipt.Equal(*expected.LinuxCloneCheckoutReceipt) {
		return errors.New("Linux clone promotion journal changed after its recovery snapshot")
	}
	if journal.LinuxClonePromotionReceipt != nil {
		if !linuxClonePromotionReceiptMatchesIntent(key, candidate, *journal.LinuxClonePromotionReceipt) {
			return errors.New("durable Linux clone promotion receipt differs from its immutable intent")
		}
		return nil
	}
	if !linuxClonePromotionStopProven(journal) || !linuxClonePromotionReleaseProven(journal, release) {
		return errors.New("Linux clone promotion recovery lacks its exact physical-stop and release evidence")
	}
	cloneWorkspace, ok := daemon.workspace.(linuxV2CloneWorkspace)
	if !ok {
		return errors.New("workspace service does not implement Linux clone promotion reconciliation")
	}
	grant := authority.LinuxCloneGrant{
		Intent: intent.Clone(), Seed: journal.LinuxCloneSeedReceipt.Clone(),
	}
	checkout := journal.LinuxCloneCheckoutReceipt.Clone()
	if err := grant.Validate(); err != nil {
		return fmt.Errorf("validate Linux clone promotion recovery grant: %w", err)
	}
	receipt, readErr := cloneWorkspace.ReadExistingLinuxClonePromotion(ctx, intent, candidate, journal, release)
	if errors.Is(readErr, workspace.ErrLinuxClonePromotionRefMissing) {
		_, issued := release.Snapshot()
		if !issued {
			return errors.New("Linux clone promotion ref is absent after restart and no opaque release remains for a new effect")
		}
		if err := cloneWorkspace.ValidateLinuxCloneCheckout(grant, checkout); err != nil {
			return fmt.Errorf("validate exact B checkout before promotion recovery effect: %w", err)
		}
		readErr = daemon.withLinuxV2EffectReadyTarget(ctx, key, fence, func() error {
			var promoteErr error
			receipt, promoteErr = cloneWorkspace.PromoteLinuxClone(ctx, grant, checkout, candidate, release)
			return promoteErr
		})
		if readErr != nil {
			return fmt.Errorf("create missing A-owned Linux clone promotion ref: %w", readErr)
		}
	}
	if readErr != nil {
		return fmt.Errorf("read back or complete exact A-owned Linux clone promotion: %w", readErr)
	}
	if !linuxClonePromotionReceiptMatchesIntent(key, candidate, receipt) {
		return errors.New("A-owned Linux clone promotion readback differs from the exact RunKey intent")
	}
	callbacks := daemon.linuxCloneJournalCallbacks(key, fence)
	if err := callbacks.RecordPromotion(intent, candidate, receipt); err != nil {
		return fmt.Errorf("record reconciled Linux clone promotion receipt: %w", err)
	}
	readback, err := daemon.store.LoadJournal(key)
	if err != nil || !linuxV2JournalMatchesFence(readback, key, fence) || readback.LinuxClonePromotionIntent == nil ||
		!readback.LinuxClonePromotionIntent.Equal(candidate) || readback.LinuxClonePromotionReceipt == nil ||
		!readback.LinuxClonePromotionReceipt.Equal(receipt) {
		return errors.Join(errors.New("reconciled Linux clone promotion receipt did not read back exactly"), err)
	}
	return nil
}

func linuxClonePromotionReleaseProven(journal state.RunJournal, release platform.LinuxCgroupV2Release) bool {
	proof, issued := release.Snapshot()
	if issued {
		if proof.Validate() != nil {
			return false
		}
		if owner := journal.ContainmentAuthority; owner != nil {
			return owner.StopReceipt != nil && proof.ValidForSupervisor(*owner) &&
				proof.StopReceipt != nil && proof.StopReceipt.Equal(*owner.StopReceipt) &&
				(journal.ContainmentCgroupReleaseProof == nil || journal.ContainmentCgroupReleaseProof.Equal(proof))
		}
		if handoff := journal.ContainmentHandoff; handoff != nil {
			return handoff.StopReceipt != nil && proof.ValidFor(*handoff) &&
				proof.StopReceipt != nil && proof.StopReceipt.Equal(*handoff.StopReceipt) &&
				(journal.ContainmentCgroupReleaseProof == nil || journal.ContainmentCgroupReleaseProof.Equal(proof))
		}
		return journal.ContainmentCgroupReleaseProof != nil && journal.ContainmentCgroupReleaseProof.Equal(proof)
	}
	return journal.ContainmentCgroupReleaseProof != nil &&
		journal.ContainmentCgroupReleaseProof.Validate() == nil &&
		journal.ContainmentCgroupReleaseProof.Version == authority.SupervisorHandoffVersionV2 &&
		journal.ContainmentCgroupReleaseProof.StopReceipt != nil
}

func linuxClonePromotionReceiptMatchesIntent(
	key state.RunKey,
	candidate authority.LinuxClonePromotionIntent,
	receipt authority.LinuxClonePromotionReceipt,
) bool {
	expectedRef, err := authority.LinuxClonePromotionRef(key.RunID, key.Generation)
	return err == nil && candidate.Validate() == nil && receipt.Validate() == nil &&
		receipt.Version == candidate.Version && receipt.Commit == candidate.Commit &&
		receipt.TreeDigest == candidate.TreeDigest && receipt.Ref == expectedRef
}

func linuxCloneDurableStopReady(journal state.RunJournal) bool {
	owner := journal.ContainmentAuthority
	return journal.ContainmentHandoff == nil && journal.ContainmentCgroup != nil &&
		journal.ContainmentCgroupReleaseProof == nil && owner != nil && owner.Version == authority.SupervisorVersionV2 &&
		owner.StopReceipt != nil && owner.StopReceipt.ValidFor(*owner)
}

func linuxClonePromotionStopProven(journal state.RunJournal) bool {
	if linuxCloneDurableStopReady(journal) {
		return true
	}
	proof := journal.ContainmentCgroupReleaseProof
	return proof != nil && proof.Version == authority.SupervisorHandoffVersionV2 && proof.Validate() == nil &&
		proof.StopReceipt != nil
}
