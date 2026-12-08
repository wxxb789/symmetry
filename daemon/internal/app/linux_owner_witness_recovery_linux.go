//go:build linux && amd64

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
)

func (witness *linuxV2NativeWitnessRun) recoverExistingRun(
	ctx context.Context,
	store *state.Store,
	closeStore func(string) error,
	selectedJournal state.RunJournal,
	output io.Writer,
) error {
	request := witness.request
	value := witness.config
	key := state.RunKey{RunID: request.RunKey.RunID, Generation: request.RunKey.Generation}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("reload selected owner witness RunJournal under the Store lock: %w", err)
	}
	if err := verifyLinuxV2NativeWitnessSelectedJournal(selectedJournal, journal); err != nil {
		return err
	}
	if request.Case == "stage_replay" && linuxV2NativeWitnessHasLegacyLinuxOwner(journal) {
		return witness.recoverLegacyRun(ctx, store, closeStore, journal, output)
	}
	if err := validateLinuxV2NativeWitnessExistingJournal(journal, request); err != nil {
		return err
	}
	ownerLoss, recoveryErr := recoverLinuxV2NativeWitnessRunKey(ctx, value, store, journal, request)
	witness.summary.OwnerLoss = ownerLoss
	journal, err = store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read selected owner witness RunJournal after exact-key recovery: %w", err)
	}
	if err := validateLinuxV2NativeWitnessExistingJournal(journal, request); err != nil {
		return err
	}
	if recoveryErr == nil && request.Case == "stage_replay" && journal.LinuxCloneIntent != nil &&
		journal.LinuxCloneCheckoutReceipt == nil && journal.LinuxClonePromotionReceipt == nil {
		cloneRecovery := &daemon{
			config: value, store: store, workspace: workspace.New(value.Workspaces), recoveryOnly: true,
			background: ctx, running: make(map[state.RunKey]*runningRun),
		}
		// A pre-checkout clone is either cleaned up or retained by design: the cleanup
		// always runs, and only an unchanged durable row may be named as that retention.
		preCleanup := journal
		cleanupErr := cloneRecovery.cleanupRecoveredWorkspace(ctx, journal, false)
		journal, err = store.LoadJournal(key)
		if err != nil {
			return fmt.Errorf("read no-checkout owner witness journal after clone cleanup: %w", err)
		}
		switch {
		case cleanupErr == nil:
		case linuxV2NativeWitnessCloneRetentionAfterRelease(preCleanup, journal):
			witness.summary.Clone.Retention = linuxV2NativeWitnessCloneRetentionRetainedAfterRelease
		default:
			recoveryErr = cleanupErr
		}
		if err := validateLinuxV2NativeWitnessExistingJournal(journal, request); err != nil {
			return err
		}
	}
	if recoveryErr != nil {
		if refusal, refused := linuxV2NativeWitnessRecoveryRefusal(request.Case, journal, recoveryErr); refused {
			if request.Case == "stage_replay" {
				if err := witness.writeRecoveryRefusal(output, refusal); err != nil {
					return err
				}
			}
			return fmt.Errorf("recover existing owner witness RunJournal without launch: %s: %w", refusal, recoveryErr)
		}
		if err := witness.summarizeJournal(journal, false); err != nil {
			return err
		}
		witness.summary.Outcome = "unresolved"
		witness.summary.RecoveryState = "unresolved"
		witness.summary.JournalUnproven = true
		witness.summary.FailureCategory = "containment_unproven"
		if err := witness.restoreStageMarkers(); err != nil {
			return err
		}
		witness.normalizeStageReplayTarget()
		return witness.finalizeRecoveredSummary(closeStore, "close unresolved owner witness Store before summary", output)
	}
	if err := witness.summarizeJournal(journal, true); err != nil {
		return err
	}
	witness.summary.InstalledOwnerVerified = true
	if request.Case == "stage_replay" {
		switch witness.summary.RecoveryState {
		case "released", "pre_gate_released":
			witness.summary.Outcome = "recovered"
		case "aborted_no_target":
			witness.summary.Outcome = "aborted_no_target"
		case "no_native_effects":
			witness.summary.Outcome = "no_native_effects"
		case "unresolved":
			witness.summary.Outcome = "unresolved"
			witness.summary.JournalUnproven = true
			witness.summary.FailureCategory = "containment_unproven"
		default:
			return errors.New("stage replay recovery produced no exact durable recovery state")
		}
	} else {
		witness.summary.Outcome = "recovered"
	}
	if err := witness.restoreStageMarkers(); err != nil {
		return err
	}
	if request.Case == "stage_replay" {
		witness.normalizeStageReplayTarget()
	}
	return witness.finalizeRecoveredSummary(closeStore, "close recovered owner witness Store before summary", output)
}

func (witness *linuxV2NativeWitnessRun) recoverLegacyRun(
	ctx context.Context,
	store *state.Store,
	closeStore func(string) error,
	journal state.RunJournal,
	output io.Writer,
) error {
	request := witness.request
	key := state.RunKey{RunID: request.RunKey.RunID, Generation: request.RunKey.Generation}
	if err := validateLinuxV2NativeWitnessLegacyJournal(journal, request); err != nil {
		return err
	}
	witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
	legacyStop := linuxV2NativeWitnessLegacyStop(journal)
	_, recoveryErr := recoverLinuxV2NativeWitnessRunKey(ctx, witness.config, store, journal, request)
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read exact legacy owner witness RunJournal after recovery: %w", err)
	}
	if err := validateLinuxV2NativeWitnessLegacyJournalIdentity(journal, request); err != nil {
		return err
	}
	if linuxV2NativeWitnessLegacyJournalUnproven(journal) {
		witness.summary.Outcome = "unresolved"
		witness.summary.RecoveryState = "unresolved"
		witness.summary.JournalUnproven = true
		witness.summary.FailureCategory = "containment_unproven"
	} else if recoveryErr != nil {
		return errors.New("legacy v1 recovery failed after its exact RunJournal was cleared")
	} else {
		witness.summary.Outcome = "no_native_effects"
		witness.summary.RecoveryState = "no_native_effects"
		witness.summary.Stop = legacyStop
	}
	return witness.finalizeRecoveredSummary(closeStore, "close recovered legacy owner witness Store before summary", output)
}

func (witness *linuxV2NativeWitnessRun) finalizeRecoveredSummary(
	closeStore func(string) error,
	closeErrPrefix string,
	output io.Writer,
) error {
	if err := witness.validateFinalSummary(); err != nil {
		return err
	}
	if err := closeStore(closeErrPrefix); err != nil {
		return err
	}
	if err := witness.closeCapturedFDs(); err != nil {
		return err
	}
	return writeLinuxV2NativeWitnessSummaryAndExit(output, witness.summary)
}

func validateLinuxV2NativeWitnessExistingJournal(journal state.RunJournal, request linuxV2NativeWitnessRequest) error {
	if err := validateLinuxV2NativeWitnessJournalIdentity(journal, request); err != nil {
		return err
	}
	if journal.LinuxCloneIntent == nil || journal.LinuxCloneIntent.ResourceID != request.Subject.ResourceID ||
		journal.LinuxCloneIntent.BaseCommit != request.Subject.Commit || journal.LinuxCloneIntent.BaseTreeDigest != request.Subject.TreeDigest {
		return errors.New("existing owner witness clone intent differs from the exact Subject")
	}
	return nil
}

// The snapshot outlasts the product's 30 s owner-loss stop bound
// (platform.linuxOwnerHelperV2StopTimeout); the interval bounds only the re-lookup cadence.
const (
	linuxV2NativeWitnessOwnerLossStopWait     = 40 * time.Second
	linuxV2NativeWitnessOwnerLossPollInterval = 250 * time.Millisecond
)

type linuxV2NativeWitnessOwnerLoss struct {
	Version           int                             `json:"version"`
	Stage             string                          `json:"stage"`
	Captured          bool                            `json:"captured"`
	Helper            linuxV2NativeWitnessProcess     `json:"helper"`
	OwnerLost         bool                            `json:"owner_lost"`
	ReleaseAuthorized bool                            `json:"release_authorized,omitempty"`
	StopProof         *authority.LinuxCgroupStopProof `json:"stop_proof,omitempty"`
	Error             string                          `json:"error,omitempty"`
}

func linuxV2NativeWitnessOwnerLossStage(request linuxV2NativeWitnessRequest) string {
	if request.Case != "stage_replay" {
		return ""
	}
	switch request.Barrier.HoldAfter {
	case "native_release", "stop_receipt_durable":
		return request.Barrier.HoldAfter
	}
	return ""
}

func linuxV2NativeWitnessOwnerLossExpected(journal state.RunJournal) bool {
	reservation := journal.ContainmentCgroup
	return reservation != nil && reservation.Helper != nil && reservation.Helper.Validate() == nil &&
		reservation.HelperExit == nil && journal.ContainmentAuthority != nil
}

func validateLinuxV2NativeWitnessOwnerLoss(snapshot *linuxV2NativeWitnessOwnerLoss, request linuxV2NativeWitnessRequest) error {
	if snapshot == nil {
		return nil
	}
	if snapshot.Version != 1 || snapshot.Stage != linuxV2NativeWitnessOwnerLossStage(request) ||
		snapshot.Helper.PID <= 0 || snapshot.Helper.Identity == "" {
		return errors.New("owner-loss snapshot does not belong to the exact stage-replay hold and its held helper")
	}
	if !snapshot.Captured && snapshot.Error == "" {
		return errors.New("owner-loss snapshot neither captured the held helper nor reported why")
	}
	return nil
}

type linuxV2NativeWitnessAnchor interface {
	Discover(context.Context) (platform.LinuxOwnerAnchorIdentity, error)
	LookupHelper(context.Context, platform.LinuxOwnerAnchorGrant) (*platform.LinuxOwnerAnchorHelper, error)
}

var linuxV2NativeWitnessOwnerLossAnchor = func(owner *linuxV2OwnerResources) linuxV2NativeWitnessAnchor {
	return owner.anchor
}

func captureLinuxV2NativeWitnessOwnerLoss(
	ctx context.Context,
	recovery *daemon,
	journal state.RunJournal,
	stage string,
) *linuxV2NativeWitnessOwnerLoss {
	snapshot := &linuxV2NativeWitnessOwnerLoss{Version: 1, Stage: stage}
	reservation := journal.ContainmentCgroup
	if recovery == nil || reservation == nil || reservation.Helper == nil || reservation.Helper.Validate() != nil {
		snapshot.Error = "selected journal has no exact held helper identity"
		return snapshot
	}
	snapshot.Helper = linuxV2NativeWitnessProcess{PID: reservation.Helper.PID, Identity: reservation.Helper.Identity}
	grant := linuxV2GrantFromJournal(journal.Key(), linuxV2FenceFromJournal(journal), reservation.Clone())
	if grant.Validate() != nil {
		snapshot.Error = "selected journal has no exact held helper control grant"
		return snapshot
	}
	owner, err := recovery.linuxV2OwnerForRecovery()
	if err != nil {
		snapshot.Error = "owner-loss snapshot needs the exact recovery anchor"
		return snapshot
	}
	ownerLossAnchor := linuxV2NativeWitnessOwnerLossAnchor(owner)
	identity, err := ownerLossAnchor.Discover(ctx)
	if err != nil || !identity.Process.Equal(reservation.Anchor) || !identity.Parent.Equal(reservation.Parent) ||
		identity.OwnerUID != reservation.OwnerUID {
		snapshot.Error = "owner-loss snapshot anchor differs from the durable reservation"
		return snapshot
	}
	deadline := time.Now().Add(linuxV2NativeWitnessOwnerLossStopWait)
	var lastErr error
	for {
		helper, lookupErr := ownerLossAnchor.LookupHelper(ctx, grant)
		if lookupErr != nil {
			lastErr = lookupErr
		} else if helper.Control == nil || helper.PID != reservation.Helper.PID || helper.Identity != reservation.Helper.Identity {
			// The anchor's terminal helper_exited carries no control, and the owner-loss latch plus
			// the helper's own cached stop proof live only inside the gone helper, so the exact exit ends the poll.
			exited := helper.Control == nil && helper.PID == reservation.Helper.PID && helper.Identity == reservation.Helper.Identity
			lastErr = errors.New("anchor returned no live exact held helper for the owner-loss snapshot")
			_ = helper.Close()
			if exited {
				snapshot.Error = lastErr.Error()
				return snapshot
			}
		} else {
			status, statusErr := helper.Control.Status(ctx)
			_ = helper.Close()
			if statusErr != nil {
				lastErr = statusErr
			} else {
				snapshot.Captured = true
				snapshot.OwnerLost = status.OwnerLost
				if evidence := status.StopEvidence; evidence != nil {
					snapshot.ReleaseAuthorized = evidence.AnchorStop != nil && evidence.AnchorStop.GateReleaseAuthorized
					proof := evidence.Proof
					snapshot.StopProof = &proof
				}
				_ = status.Close()
				if status.OwnerLost && status.StopEvidence != nil {
					return snapshot
				}
				lastErr = errors.New("held helper has not latched owner loss with its cached stop proof yet")
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(linuxV2NativeWitnessOwnerLossPollInterval):
		}
	}
	if lastErr != nil {
		snapshot.Error = lastErr.Error()
	}
	return snapshot
}

// The two seams are variables so the owned ordering row can prove the snapshot is taken before the
// recovery's first stop without a live anchor.
var (
	linuxV2NativeWitnessCaptureOwnerLoss = captureLinuxV2NativeWitnessOwnerLoss
	linuxV2NativeWitnessInvokeRecovery   = recoverContainmentOnlyJournals
)

func recoverLinuxV2NativeWitnessRunKey(
	ctx context.Context,
	value config.Config,
	store journalStore,
	journal state.RunJournal,
	request linuxV2NativeWitnessRequest,
) (*linuxV2NativeWitnessOwnerLoss, error) {
	if ctx == nil || store == nil || journal.Key() == (state.RunKey{}) {
		return nil, errors.New("exact owner-witness recovery requires its live context, locked Store, and selected RunJournal")
	}
	var recoveryContext context.Context
	recovery := &daemon{
		config: value,
		store:  store,
		options: options{
			store: store, clock: time.Now,
			terminatePersist: func(pid int, identity string) error {
				return terminatePersistedProcessWithContext(recoveryContext, pid, identity)
			},
			terminatePersistAuthority:             terminatePersistedProcessWithAuthority,
			terminatePersistAuthorityWithScanSeal: terminatePersistedProcessWithAuthorityScanSeal,
		},
		recoveryOnly:       true,
		running:            make(map[state.RunKey]*runningRun),
		recoveredStops:     make(map[state.RunKey]recoveredProcessStop),
		retainedWorkspaces: make(map[state.RunKey]struct{}),
	}
	defer recovery.close()
	var ownerLoss *linuxV2NativeWitnessOwnerLoss
	if stage := linuxV2NativeWitnessOwnerLossStage(request); stage != "" && linuxV2NativeWitnessOwnerLossExpected(journal) {
		// The capture gets its own bound: the recovery's CleanupTimeout budget starts after it.
		captureContext, captureCancel := context.WithTimeout(ctx, linuxV2NativeWitnessOwnerLossStopWait)
		ownerLoss = linuxV2NativeWitnessCaptureOwnerLoss(captureContext, recovery, journal, stage)
		captureCancel()
	}
	recoveryContext, cancel := context.WithTimeout(ctx, value.CleanupTimeout())
	defer cancel()
	recovery.background = recoveryContext
	return ownerLoss, linuxV2NativeWitnessInvokeRecovery(recoveryContext, recovery, []state.RunJournal{journal})
}

func selectLinuxV2NativeWitnessJournal(
	journals []state.RunJournal,
	request linuxV2NativeWitnessRequest,
) (state.RunJournal, bool, error) {
	key := state.RunKey{RunID: request.RunKey.RunID, Generation: request.RunKey.Generation}
	var selected state.RunJournal
	found := false
	for _, journal := range journals {
		if journal.Key() != key {
			continue
		}
		if found {
			return state.RunJournal{}, false, errors.New("owner witness StateDir contains duplicate exact RunKey rows")
		}
		selected = journal
		found = true
	}
	if found {
		if request.Case == "stage_replay" && linuxV2NativeWitnessHasLegacyLinuxOwner(selected) {
			if err := validateLinuxV2NativeWitnessLegacyJournal(selected, request); err != nil {
				return state.RunJournal{}, false, err
			}
		} else if err := validateLinuxV2NativeWitnessExistingJournal(selected, request); err != nil {
			return state.RunJournal{}, false, err
		}
		return selected, true, nil
	}
	if request.ReplayRequired {
		return state.RunJournal{}, false, errLinuxV2NativeWitnessReplayTargetMissing
	}
	return state.RunJournal{}, false, nil
}

func verifyLinuxV2NativeWitnessSelectedJournal(selected, reloaded state.RunJournal) error {
	if selected.Key() != reloaded.Key() {
		return errors.New("selected owner witness RunJournal changed its exact RunKey before recovery")
	}
	selectedBytes, err := json.Marshal(selected)
	if err != nil {
		return fmt.Errorf("encode selected owner witness RunJournal: %w", err)
	}
	reloadedBytes, err := json.Marshal(reloaded)
	if err != nil {
		return fmt.Errorf("encode reloaded owner witness RunJournal: %w", err)
	}
	if !bytes.Equal(selectedBytes, reloadedBytes) {
		return errors.New("selected owner witness RunJournal changed before exact-key recovery")
	}
	return nil
}

func validateLinuxV2NativeWitnessJournalIdentity(journal state.RunJournal, request linuxV2NativeWitnessRequest) error {
	key := state.RunKey{RunID: request.RunKey.RunID, Generation: request.RunKey.Generation}
	if journal.Key() != key || journal.RuntimeID != request.Fence.RuntimeID || journal.ClaimedRuntimeEpoch != request.Fence.RuntimeEpoch ||
		journal.ClaimID != request.Fence.ClaimID || journal.LeaseToken != request.Fence.LeaseToken ||
		!journal.LeaseExpiresAt.Equal(request.Claim.LeaseExpiresAt) ||
		journal.WorkspaceBindingKey != request.Claim.Work.Workspace || !linuxV2WitnessWorkEqual(journal.Work, request.Claim.Work) {
		return errors.New("existing owner witness journal differs from the exact authentic claim/fence")
	}
	return nil
}

func linuxV2NativeWitnessHasLegacyLinuxOwner(journal state.RunJournal) bool {
	if journal.ContainmentHandoff != nil {
		return journal.ContainmentHandoff.Version == authority.SupervisorHandoffVersion &&
			journal.ContainmentHandoff.OwnerKind == authority.OwnerKindLinuxHelper
	}
	return journal.ContainmentAuthority != nil && journal.ContainmentAuthority.Version == authority.SupervisorVersion &&
		journal.ContainmentAuthority.OwnerKind == authority.OwnerKindLinuxHelper
}

func validateLinuxV2NativeWitnessLegacyJournal(journal state.RunJournal, request linuxV2NativeWitnessRequest) error {
	if err := validateLinuxV2NativeWitnessLegacyJournalIdentity(journal, request); err != nil {
		return err
	}
	if !linuxV2NativeWitnessHasLegacyLinuxOwner(journal) {
		return errors.New("stage replay journal has no exact legacy Linux helper handoff or authority")
	}
	return nil
}

func validateLinuxV2NativeWitnessLegacyJournalIdentity(journal state.RunJournal, request linuxV2NativeWitnessRequest) error {
	if err := validateLinuxV2NativeWitnessJournalIdentity(journal, request); err != nil {
		return err
	}
	if journal.ContainmentCgroup != nil || journal.ContainmentCgroupReleaseProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil ||
		journal.LinuxCloneIntent != nil || journal.LinuxCloneSeedReceipt != nil || journal.LinuxCloneCheckoutReceipt != nil ||
		journal.LinuxClonePromotionIntent != nil || journal.LinuxClonePromotionReceipt != nil ||
		journal.LinuxCloneAbortProof != nil || journal.LinuxCloneAbortPending {
		return errors.New("legacy StageReplay journal contains v2 cgroup or clone authority")
	}
	if journal.ContainmentHandoff != nil && (journal.ContainmentHandoff.Version != authority.SupervisorHandoffVersion ||
		journal.ContainmentHandoff.OwnerKind != authority.OwnerKindLinuxHelper) {
		return errors.New("legacy StageReplay handoff is not an exact v1 Linux helper owner")
	}
	if journal.ContainmentAuthority != nil && (journal.ContainmentAuthority.Version != authority.SupervisorVersion ||
		journal.ContainmentAuthority.OwnerKind != authority.OwnerKindLinuxHelper) {
		return errors.New("legacy StageReplay authority is not an exact v1 Linux helper owner")
	}
	if handoff := journal.ContainmentHandoff; handoff != nil && handoff.StopReceipt != nil &&
		(handoff.StopReceipt.Version != authority.SupervisorVersion || handoff.StopReceipt.LinuxProof != nil ||
			!handoff.StopReceipt.ValidForHandoff(*handoff)) {
		return errors.New("legacy StageReplay handoff receipt is not an exact v1 stop receipt")
	}
	if owner := journal.ContainmentAuthority; owner != nil && owner.StopReceipt != nil &&
		(owner.StopReceipt.Version != authority.SupervisorVersion || owner.StopReceipt.LinuxProof != nil ||
			!owner.StopReceipt.ValidFor(*owner)) {
		return errors.New("legacy StageReplay authority receipt is not an exact v1 stop receipt")
	}
	if journal.ContainmentHandoff != nil && journal.ContainmentAuthority != nil {
		return errors.New("legacy StageReplay journal has conflicting pending and committed owners")
	}
	return nil
}

func linuxV2NativeWitnessLegacyJournalUnproven(journal state.RunJournal) bool {
	return journal.HasProcessDetails() || journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil ||
		journal.ContainmentScans != nil || journal.ContainmentUnproven
}

func linuxV2NativeWitnessLegacyStop(journal state.RunJournal) (summary linuxV2NativeWitnessStop) {
	if journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Version == authority.SupervisorHandoffVersion &&
		journal.ContainmentHandoff.StopReceipt != nil && journal.ContainmentHandoff.StopReceipt.Version == authority.SupervisorVersion &&
		journal.ContainmentHandoff.StopReceipt.ValidForHandoff(*journal.ContainmentHandoff) {
		linuxV2NativeWitnessSummarizeStop(&summary, *journal.ContainmentHandoff.StopReceipt)
	} else if journal.ContainmentAuthority != nil && journal.ContainmentAuthority.Version == authority.SupervisorVersion &&
		journal.ContainmentAuthority.StopReceipt != nil && journal.ContainmentAuthority.StopReceipt.Version == authority.SupervisorVersion &&
		journal.ContainmentAuthority.StopReceipt.ValidFor(*journal.ContainmentAuthority) {
		linuxV2NativeWitnessSummarizeStop(&summary, *journal.ContainmentAuthority.StopReceipt)
	}
	return summary
}

func linuxV2NativeWitnessJournalHasUnresolvedAuthority(journal state.RunJournal) bool {
	if journal.ContainmentCgroupReleaseProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil {
		return false
	}
	if journal.HasProcessDetails() || journal.ContainmentCgroup != nil || journal.ContainmentAuthority != nil ||
		journal.ContainmentHandoff != nil || journal.ContainmentUnproven || journal.ContainmentScans != nil ||
		journal.LinuxCloneAbortPending {
		return true
	}
	return journal.LinuxCloneIntent != nil && journal.LinuxCloneAbortProof == nil && journal.LinuxClonePromotionReceipt == nil
}

// Bounded refusal vocabulary: a refusal document carries codes only, never a
// path, PID, command line or raw error text.
const (
	linuxV2NativeWitnessRefusalCaseNotStageReplay                = "case_not_stage_replay"
	linuxV2NativeWitnessRefusalJournalWithoutUnresolvedAuthority = "journal_without_unresolved_authority"
	linuxV2NativeWitnessRefusalReasonReleaseProof                = "release_proof_present"
	linuxV2NativeWitnessRefusalReasonCloneAbortProof             = "clone_abort_proof_present"
	linuxV2NativeWitnessRefusalReasonClonePromotionReceipt       = "clone_promotion_receipt_present"
	linuxV2NativeWitnessRefusalReasonNoUnresolvedTerm            = "no_unresolved_term"
	linuxV2NativeWitnessRecoveryClassCancelled                   = "cancelled"
	linuxV2NativeWitnessRecoveryClassTimeout                     = "timeout"
	linuxV2NativeWitnessRecoveryClassOwnerLost                   = "owner_lost"
	linuxV2NativeWitnessRecoveryClassHelperRecoveryOnly          = "helper_recovery_only"
	linuxV2NativeWitnessRecoveryClassOutcomeUnknown              = "outcome_unknown"
	linuxV2NativeWitnessRecoveryClassGateNeverProduced           = "gate_never_produced"
	linuxV2NativeWitnessRecoveryClassCgroupUnresolved            = "cgroup_unresolved"
	linuxV2NativeWitnessRecoveryClassRecoveryFailed              = "recovery_failed"
)

type linuxV2NativeWitnessRefusal struct {
	Guard              string `json:"guard"`
	Reason             string `json:"reason,omitempty"`
	RecoveryErrorClass string `json:"recovery_error_class,omitempty"`
}

func (refusal linuxV2NativeWitnessRefusal) String() string {
	message := "refusal=" + refusal.Guard
	if refusal.Reason != "" {
		message += " reason=" + refusal.Reason
	}
	if refusal.RecoveryErrorClass != "" {
		message += " recovery_error_class=" + refusal.RecoveryErrorClass
	}
	return message
}

func (refusal linuxV2NativeWitnessRefusal) Validate() error {
	switch refusal.Guard {
	case linuxV2NativeWitnessRefusalCaseNotStageReplay, linuxV2NativeWitnessRefusalJournalWithoutUnresolvedAuthority:
	default:
		return fmt.Errorf("owner witness refusal names an unknown guard %q", refusal.Guard)
	}
	switch refusal.Reason {
	case "", linuxV2NativeWitnessRefusalReasonReleaseProof, linuxV2NativeWitnessRefusalReasonCloneAbortProof,
		linuxV2NativeWitnessRefusalReasonClonePromotionReceipt, linuxV2NativeWitnessRefusalReasonNoUnresolvedTerm:
	default:
		return fmt.Errorf("owner witness refusal names an unknown journal reason %q", refusal.Reason)
	}
	switch refusal.RecoveryErrorClass {
	case "", linuxV2NativeWitnessRecoveryClassCancelled, linuxV2NativeWitnessRecoveryClassTimeout,
		linuxV2NativeWitnessRecoveryClassOwnerLost, linuxV2NativeWitnessRecoveryClassHelperRecoveryOnly,
		linuxV2NativeWitnessRecoveryClassOutcomeUnknown, linuxV2NativeWitnessRecoveryClassGateNeverProduced,
		linuxV2NativeWitnessRecoveryClassCgroupUnresolved, linuxV2NativeWitnessRecoveryClassRecoveryFailed:
	default:
		return fmt.Errorf("owner witness refusal names an unknown recovery error class %q", refusal.RecoveryErrorClass)
	}
	return nil
}

// linuxV2NativeWitnessUnresolvedAuthorityRefusalReason names a present term when
// one decided the authority guard, else reports no_unresolved_term.
func linuxV2NativeWitnessUnresolvedAuthorityRefusalReason(journal state.RunJournal) string {
	if journal.ContainmentCgroupReleaseProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil {
		return linuxV2NativeWitnessRefusalReasonReleaseProof
	}
	if journal.LinuxCloneIntent != nil {
		if journal.LinuxCloneAbortProof != nil {
			return linuxV2NativeWitnessRefusalReasonCloneAbortProof
		}
		if journal.LinuxClonePromotionReceipt != nil {
			return linuxV2NativeWitnessRefusalReasonClonePromotionReceipt
		}
	}
	return linuxV2NativeWitnessRefusalReasonNoUnresolvedTerm
}

func linuxV2NativeWitnessRecoveryErrorClass(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.Canceled):
		return linuxV2NativeWitnessRecoveryClassCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return linuxV2NativeWitnessRecoveryClassTimeout
	case errors.Is(err, platform.ErrLinuxOwnerHelperV2OwnerLost):
		return linuxV2NativeWitnessRecoveryClassOwnerLost
	case errors.Is(err, platform.ErrLinuxOwnerHelperV2RecoveryOnly):
		return linuxV2NativeWitnessRecoveryClassHelperRecoveryOnly
	case errors.Is(err, linuxgate.ErrOutcomeUnknown):
		return linuxV2NativeWitnessRecoveryClassOutcomeUnknown
	case errors.Is(err, linuxgate.ErrGateNeverProduced):
		return linuxV2NativeWitnessRecoveryClassGateNeverProduced
	case errors.Is(err, platform.ErrLinuxCgroupV2Unresolved):
		return linuxV2NativeWitnessRecoveryClassCgroupUnresolved
	default:
		return linuxV2NativeWitnessRecoveryClassRecoveryFailed
	}
}

// linuxV2NativeWitnessRecoveryRefusal returns refused=true when a failed
// recovery may not launch; the journal terms that kept the authority are the only reason.
func linuxV2NativeWitnessRecoveryRefusal(caseName string, journal state.RunJournal, recoveryErr error) (linuxV2NativeWitnessRefusal, bool) {
	refusal := linuxV2NativeWitnessRefusal{RecoveryErrorClass: linuxV2NativeWitnessRecoveryErrorClass(recoveryErr)}
	if caseName != "stage_replay" {
		refusal.Guard = linuxV2NativeWitnessRefusalCaseNotStageReplay
		return refusal, true
	}
	if !linuxV2NativeWitnessJournalHasUnresolvedAuthority(journal) {
		refusal.Guard = linuxV2NativeWitnessRefusalJournalWithoutUnresolvedAuthority
		refusal.Reason = linuxV2NativeWitnessUnresolvedAuthorityRefusalReason(journal)
		return refusal, true
	}
	return linuxV2NativeWitnessRefusal{}, false
}

func linuxV2NativeWitnessJournalPhysicallyReleased(journal state.RunJournal) bool {
	if journal.HasProcessDetails() || journal.ContainmentCgroup != nil || journal.ContainmentAuthority != nil ||
		journal.ContainmentHandoff != nil || journal.ContainmentUnproven || journal.ContainmentScans != nil {
		return false
	}
	if proof := journal.ContainmentCgroupReleaseProof; proof != nil {
		return proof.Validate() == nil && proof.Version == authority.SupervisorHandoffVersionV2 && proof.StopReceipt != nil &&
			proof.StopReceipt.Version == authority.SupervisorVersionV2
	}
	if proof := journal.ContainmentCgroupPreGateReleaseProof; proof != nil {
		return proof.Validate() == nil && proof.Receipt.Validate() == nil
	}
	return false
}

// linuxV2NativeWitnessCloneRetentionAfterRelease names the retention a normal release
// leaves behind: the cleanup refused and left the durable pre-checkout row unchanged.
func linuxV2NativeWitnessCloneRetentionAfterRelease(before, after state.RunJournal) bool {
	if !linuxV2NativeWitnessCloneRetainedAfterRelease(after) {
		return false
	}
	beforeBytes, beforeErr := json.Marshal(before)
	afterBytes, afterErr := json.Marshal(after)
	return beforeErr == nil && afterErr == nil && bytes.Equal(beforeBytes, afterBytes)
}

// linuxV2NativeWitnessCloneRetainedAfterRelease reports the exact pre-checkout shape
// the state admission arm admits, so the witness naming cannot drift from it.
func linuxV2NativeWitnessCloneRetainedAfterRelease(journal state.RunJournal) bool {
	return state.LinuxV2ReleasedCloneRetainedAfterRelease(journal) && linuxV2NativeWitnessJournalPhysicallyReleased(journal)
}

// linuxV2NativeWitnessCloneRetentionError rejects a named retention that is not the
// exact pre-checkout release this vocabulary covers.
func linuxV2NativeWitnessCloneRetentionError(caseName string, summary linuxV2NativeWitnessSummary) error {
	retention := summary.Clone.Retention
	if retention == "" {
		return nil
	}
	if retention != linuxV2NativeWitnessCloneRetentionRetainedAfterRelease || caseName != "stage_replay" ||
		summary.RecoveryState != "released" || summary.JournalUnproven || summary.Clone.CheckoutReady ||
		summary.Clone.IntentSHA256 == "" || summary.Clone.SeedDigest == "" {
		return errors.New("clone retention outcome is not the exact retained pre-checkout release")
	}
	return nil
}

const linuxV2NativeWitnessCloneRetentionRetainedAfterRelease = "retained_after_release"
