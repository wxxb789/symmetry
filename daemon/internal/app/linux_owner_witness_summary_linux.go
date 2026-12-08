//go:build linux && amd64

package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// linuxV2NativeWitnessUnresolvedSummaryTripped names each tripped unresolved
// predicate by property only; the e2e accepts an exact versioned physical-stop proof here.
func linuxV2NativeWitnessUnresolvedSummaryTripped(summary linuxV2NativeWitnessSummary) []string {
	tripped := make([]string, 0, 4)
	add := func(condition bool, name string) {
		if condition {
			tripped = append(tripped, name)
		}
	}
	add(summary.Outcome != "unresolved", "outcome")
	add(summary.FailureCategory != "containment_unproven", "failure_category")
	add(!summary.JournalUnproven, "journal_unproven")
	add(summary.NoTargetAbort, "no_target_abort")
	add(summary.Release.AnchorRetired, "release.anchor_retired")
	add(summary.Release.OpaquePlatformRelease, "release.opaque_platform_release")
	add(summary.Release.ClearPersisted, "release.clear_persisted")
	add(summary.Release.LeafRemoved, "release.leaf_removed")
	add(summary.Stop.ReceiptVersion != 0 && !linuxV2NativeWitnessStopSummaryHasPhysicalProof(summary.Stop), "stop.receipt_version")
	add(summary.Stages.JournalCleared, "stages.journal_cleared")
	return tripped
}

func (witness *linuxV2NativeWitnessRun) validateFinalSummary() error {
	if err := validateLinuxV2NativeWitnessOwnerLoss(witness.summary.OwnerLoss, witness.request); err != nil {
		return err
	}
	if err := linuxV2NativeWitnessCloneRetentionError(witness.request.Case, witness.summary); err != nil {
		return err
	}
	if witness.request.Case == "codex_containment" || witness.request.Case == "claude_containment" {
		if witness.summary.Containment == nil || !witness.summary.Containment.NativeOpenReached {
			return errors.New("native containment witness did not reach the credential-free native Open boundary")
		}
		if !filepath.IsAbs(witness.summary.NativeBinary) ||
			!strings.HasPrefix(witness.summary.NativeBinarySHA256, "sha256:") ||
			len(witness.summary.NativeBinarySHA256) != len("sha256:")+64 {
			return errors.New("native containment witness lacks its exact executable path or digest")
		}
	}
	if witness.request.Case == "stage_replay" {
		if !linuxV2NativeWitnessValidReleaseState(witness.summary.NativeReleaseState) {
			return errors.New("stage replay omitted its tri-state native RELEASE assessment")
		}
		if witness.summary.Stages.NativeReleased !=
			(witness.summary.NativeReleaseState == linuxV2NativeWitnessNativeReleaseReleased) {
			return errors.New("stage replay nativeReleased flag differs from the explicit tri-state")
		}
		if witness.summary.ResponseLostAfter != "" && witness.summary.FailureCategory == "response_lost" {
			return witness.validateStageReplayResponseLostSummary()
		}
		if witness.summary.HelperDropObserved {
			if !linuxV2NativeWitnessHelperDropSupported(witness.summary.HelperDropOperation) ||
				witness.summary.ResponseLostAfter != witness.summary.HelperDropOperation {
				return errors.New("stage replay helper-drop summary lacks its exact authenticated operation")
			}
		}
		switch witness.summary.RecoveryState {
		case "unresolved":
			if tripped := linuxV2NativeWitnessUnresolvedSummaryTripped(witness.summary); len(tripped) > 0 {
				return fmt.Errorf("stage replay unresolved outcome lacks retained journal/owner uncertainty: tripped %s", strings.Join(tripped, ","))
			}
			return nil
		case "aborted_no_target":
			if witness.summary.Outcome != "aborted_no_target" || !witness.summary.NoTargetAbort || witness.summary.JournalUnproven ||
				witness.summary.NativeReleaseState != linuxV2NativeWitnessNativeReleaseNotReleased ||
				witness.summary.Release.OpaquePlatformRelease || witness.summary.Release.ClearPersisted {
				return errors.New("stage replay no-target abort differs from its explicit non-receipt tombstone")
			}
			return nil
		case "no_native_effects":
			if witness.summary.Outcome != "no_native_effects" || witness.summary.JournalUnproven || witness.summary.NoTargetAbort ||
				witness.summary.NativeReleaseState != linuxV2NativeWitnessNativeReleaseNotReleased ||
				witness.summary.Release.OpaquePlatformRelease || witness.summary.Release.ClearPersisted {
				return errors.New("stage replay no-native-effects outcome contains unexplained owner evidence")
			}
			return nil
		case "released", "pre_gate_released":
			if witness.summary.JournalUnproven || witness.summary.NoTargetAbort {
				return errors.New("stage replay released outcome carries unresolved or no-target authority")
			}
			return witness.validateStageReplayPhysicalStopSummary()
		default:
			return errors.New("stage replay outcome has an unknown recovery state")
		}
	}
	if err := witness.validatePhysicalStopSummary(); err != nil {
		return err
	}
	if witness.request.Case == "wsl2_denial" {
		if witness.summary.FailureCategory == "" || witness.summary.Health.Healthy || witness.summary.Health.PeerVerified {
			return errors.New("WSL2 denial witness did not observe an exact supported peer permission denial")
		}
		if witness.summary.Target.PID == 0 {
			return nil
		}
		if !witness.summary.Stages.InitialLeaseAcked || !witness.summary.Stages.CheckoutReady || !witness.summary.Stages.NativeReleased {
			return errors.New("WSL2 peer denial lacks the exact initial-lease/checkout/RELEASE observation")
		}
		return nil
	}
	if witness.summary.FailureCategory != "" {
		return errors.New("positive native owner witness encountered a peer permission denial")
	}
	if witness.summary.Harness == config.RuntimeHarnessPi && (witness.summary.ProviderAction.Outcome != state.ProviderActionOutcomeSucceeded || witness.summary.ProviderAction.CompletedCount != 1) {
		return errors.New("isolated Pi owner witness did not complete exactly one real brokered resource.sync")
	}
	if witness.summary.Harness == config.RuntimeHarnessOpenCode && (!witness.summary.Health.Healthy || !witness.summary.Health.PeerVerified) {
		return errors.New("isolated OpenCode owner witness did not complete an exact B peer-verified health request")
	}
	if witness.summary.Harness == config.RuntimeHarnessOpenCode && (!witness.summary.Health.NetworkNamespaceVerified ||
		witness.summary.Health.NetworkNamespace != witness.summary.Target.NetworkNamespace ||
		witness.summary.Health.PeerPID != witness.summary.Target.PID || witness.summary.Health.PeerIdentity != witness.summary.Target.Identity) {
		return errors.New("OpenCode health summary is not bound to the exact target PID and network namespace")
	}
	if witness.request.Case == "codex_native_turn" {
		codex := witness.summary.Codex
		if codex == nil || codex.ResultKind != string(harness.ResultSucceeded) ||
			codex.SemanticKind != string(protocol.TaskResultCandidateCompletion) ||
			!strings.HasPrefix(codex.ArtifactSHA256, "sha256:") || len(codex.ArtifactSHA256) != len("sha256:")+64 ||
			codex.UsageEvents == 0 {
			return errors.New("Codex owner witness lacks a successful candidate result, artifact digest, or usage observation")
		}
	}
	if witness.request.Case == "helper_sigkill_detached_child" || witness.request.Case == "daemon_sigkill_helper_survives_detached_child" {
		child := witness.summary.DetachedChild
		if child == nil || !child.PIDFDVerified || !child.LeafMembershipVerified {
			return errors.New("detached-child witness lacks exact pidfd and run-leaf membership evidence")
		}
		if witness.request.Case == "helper_sigkill_detached_child" && !child.AnchorReaped {
			return errors.New("helper-loss witness lacks exact anchor descendant-reap evidence")
		}
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) validateStageReplayResponseLostSummary() error {
	summary := witness.summary
	if summary.Outcome != "unresolved" || summary.RecoveryState != "unresolved" || !summary.JournalUnproven ||
		summary.FailureCategory != "response_lost" || summary.ResponseLostAfter == "" {
		return errors.New("StageReplay response-loss summary lacks its unresolved run outcome")
	}
	localDrop := witness.request.DropAckAfter != "" && witness.request.DropAckAfter == summary.ResponseLostAfter &&
		linuxV2NativeWitnessAckLossSupported(summary.ResponseLostAfter) && !summary.HelperDropObserved
	helperDrop := witness.request.DropAckAfter == "" && summary.HelperDropObserved &&
		summary.HelperDropOperation == summary.ResponseLostAfter &&
		linuxV2NativeWitnessHelperDropSupported(summary.ResponseLostAfter)
	if !localDrop && !helperDrop {
		return errors.New("StageReplay response-loss summary differs from its exact App/helper boundary")
	}
	if localDrop && !linuxV2NativeWitnessStageObserved(summary.Stages, summary.ResponseLostAfter) {
		return errors.New("StageReplay lost ACK is not preceded by its exact durable stage")
	}
	if summary.NoTargetAbort {
		if summary.ResponseLostAfter != linuxV2NativeWitnessHelperStage &&
			summary.ResponseLostAfter != linuxV2NativeWitnessLauncherStage &&
			summary.ResponseLostAfter != linuxV2NativeWitnessGateStage ||
			summary.Stop.ReceiptVersion != 0 || summary.Release.OpaquePlatformRelease ||
			summary.Release.ClearPersisted || summary.Stages.JournalCleared {
			return errors.New("response-loss no-target tombstone contains a target stop or opaque release")
		}
		return nil
	}
	switch summary.ResponseLostAfter {
	case linuxV2NativeWitnessStopReceiptStage, "ack-stop-receipt":
		if !linuxV2NativeWitnessStopSummaryHasPhysicalProof(summary.Stop) || !summary.Stages.StopReceiptDurable ||
			summary.Release.OpaquePlatformRelease ||
			summary.Release.LeafRemoved || summary.Release.ClearPersisted || summary.Stages.LeafRemoved ||
			summary.Stages.JournalCleared {
			return errors.New("lost stop-receipt ACK lacks the exact retained v2 receipt/pending owner")
		}
	case linuxV2NativeWitnessClearedStage:
		if !linuxV2NativeWitnessStopSummaryHasPhysicalProof(summary.Stop) || !summary.Stages.StopReceiptDurable ||
			summary.Release.Version != authority.SupervisorHandoffVersionV2 || !summary.Release.OpaquePlatformRelease ||
			!summary.Release.LeafRemoved || !summary.Release.ClearPersisted || summary.Release.AnchorRetired ||
			!summary.Stages.LeafRemoved || !summary.Stages.JournalCleared {
			return errors.New("lost journal-clear ACK lacks its receipt-backed v2 release tombstone")
		}
	case "launcher-ready":
		if !helperDrop || !linuxV2NativeWitnessStopSummaryHasPhysicalProof(summary.Stop) ||
			!summary.Stages.StopReceiptDurable || summary.Release.Version != authority.SupervisorHandoffVersionV2 ||
			!summary.Release.OpaquePlatformRelease || !summary.Release.LeafRemoved || !summary.Release.ClearPersisted ||
			summary.Release.AnchorRetired || !summary.Stages.LeafRemoved || !summary.Stages.JournalCleared {
			return errors.New("launcher-ready loss lacks its safely stopped v2 gate and retained release tombstone")
		}
		if summary.NativeReleaseState != linuxV2NativeWitnessNativeReleaseNotReleased || summary.Stages.NativeReleased ||
			summary.Target.PID != 0 || summary.Target.Identity != "" {
			return errors.New("launcher-ready loss fabricated native B RELEASE or target execution")
		}
	default:
		if summary.Release.OpaquePlatformRelease || summary.Release.LeafRemoved || summary.Release.ClearPersisted ||
			summary.Stages.JournalCleared {
			return errors.New("pre-clear lost ACK invented a receipt-backed release tombstone")
		}
	}
	return nil
}

func linuxV2NativeWitnessStopSummaryHasPhysicalProof(stop linuxV2NativeWitnessStop) bool {
	return stop.ReceiptVersion == authority.SupervisorVersionV2 && stop.ReceiptStatus == "stopped" && stop.ProofKind != "" &&
		stop.Issuer.PID > 0 && stop.Issuer.Identity != "" && stop.Reaper.PID > 0 && stop.Reaper.Identity != "" &&
		stop.KillAcknowledged && stop.PopulatedZero && stop.NoMigrationObserved && stop.ProducerFenced && stop.DescendantsReaped &&
		stop.LauncherExit.PID > 0 && stop.LauncherExit.Identity != "" && stop.LauncherExit.Waited && stop.LauncherExit.Reaped &&
		stop.GateExit.PID > 0 && stop.GateExit.Identity != "" && stop.GateExit.Waited && stop.GateExit.Reaped
}

func linuxV2NativeWitnessStageObserved(stages linuxV2NativeWitnessStages, stage string) bool {
	switch stage {
	case linuxV2NativeWitnessHelperStage:
		return stages.HelperBound
	case linuxV2NativeWitnessLauncherStage:
		return stages.LauncherBound
	case linuxV2NativeWitnessGateStage:
		return stages.GateBound
	case linuxV2NativeWitnessPrepareStage:
		return stages.HandoffPrepared
	case linuxV2NativeWitnessCommitStage:
		return stages.HandoffCommitted
	case linuxV2NativeWitnessLeaseStage:
		return stages.InitialLeaseAcked
	case linuxV2NativeWitnessCheckoutStage:
		return stages.CheckoutReady
	case linuxV2NativeWitnessReleaseStage:
		return stages.NativeReleased
	case linuxV2NativeWitnessStopReceiptStage:
		return stages.StopReceiptDurable
	case linuxV2NativeWitnessClearedStage:
		return stages.JournalCleared
	default:
		return false
	}
}

func (witness *linuxV2NativeWitnessRun) validatePhysicalStopSummary() error {
	if err := witness.validatePhysicalStopProof(); err != nil {
		return err
	}
	if witness.request.Case != "wsl2_denial" {
		if witness.summary.Target.PID <= 0 || witness.summary.Target.Identity == "" {
			return errors.New("positive owner witness lacks the exact native target identity")
		}
		if witness.summary.JournalUnproven {
			return errors.New("positive owner witness reports an unproven RunJournal")
		}
		if witness.summary.WorkspaceRecoveryRequired && witness.summary.WorkspaceJournalCleared {
			return errors.New("positive owner witness reports both retained workspace recovery and a cleared workspace journal")
		}
	}
	if witness.summary.Target.PID > 0 && witness.summary.NativeReleaseState != linuxV2NativeWitnessNativeReleaseReleased {
		return errors.New("owner witness target PID lacks positive same-PID B RELEASE evidence")
	}
	if witness.summary.Target.PID > 0 && (!witness.summary.Stages.ReservationDurable || !witness.summary.Stages.CreateStarted ||
		!witness.summary.Stages.LeafBound || !witness.summary.Stages.HelperBound || !witness.summary.Stages.LauncherBound ||
		!witness.summary.Stages.GateBound || !witness.summary.Stages.HandoffPrepared || !witness.summary.Stages.HandoffCommitted ||
		!witness.summary.Stages.InitialLeaseAcked || !witness.summary.Stages.CheckoutReady || !witness.summary.Stages.NativeReleased) {
		return errors.New("positive owner witness lacks a durable reserve/bind/commit/lease/checkout/RELEASE stage")
	}
	if witness.summary.Target.PID > 0 {
		return witness.validateNativeTargetSummary()
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) validateStageReplayPhysicalStopSummary() error {
	if err := witness.validatePhysicalStopProof(); err != nil {
		return err
	}
	switch witness.summary.NativeReleaseState {
	case linuxV2NativeWitnessNativeReleaseNotReleased:
		if witness.summary.Stages.NativeReleased || witness.summary.Target.PID != 0 || witness.summary.Target.Identity != "" {
			return errors.New("independently held pre-RELEASE stage contains native B target evidence")
		}
		return nil
	case linuxV2NativeWitnessNativeReleaseUnknown:
		if witness.summary.Stages.NativeReleased || linuxV2NativeWitnessTargetHasBPeerEvidence(witness.summary.Target) {
			return errors.New("unknown native RELEASE state contains positive B peer evidence")
		}
		return nil
	case linuxV2NativeWitnessNativeReleaseReleased:
		if !witness.summary.Stages.NativeReleased {
			return errors.New("released native state lacks a durable release/later-stage marker")
		}
	default:
		return errors.New("stage replay native RELEASE state is invalid")
	}
	if !witness.summary.Stages.ReservationDurable || !witness.summary.Stages.CreateStarted ||
		!witness.summary.Stages.LeafBound || !witness.summary.Stages.HelperBound || !witness.summary.Stages.LauncherBound ||
		!witness.summary.Stages.GateBound || !witness.summary.Stages.HandoffPrepared || !witness.summary.Stages.HandoffCommitted ||
		!witness.summary.Stages.InitialLeaseAcked || !witness.summary.Stages.CheckoutReady {
		return errors.New("released stage replay lacks its exact durable reserve/bind/commit/lease/checkout history")
	}
	return witness.validateNativeTargetSummary()
}

func (witness *linuxV2NativeWitnessRun) validatePhysicalStopProof() error {
	if !witness.summary.Release.OpaquePlatformRelease || !witness.summary.Release.LeafRemoved ||
		!witness.summary.Release.ClearPersisted || witness.summary.Stop.ReceiptVersion != authority.SupervisorHandoffVersionV2 ||
		!witness.summary.Stop.KillAcknowledged || !witness.summary.Stop.PopulatedZero ||
		!witness.summary.Stop.NoMigrationObserved || !witness.summary.Stop.ProducerFenced ||
		!witness.summary.Stop.DescendantsReaped || !witness.summary.Release.AnchorRetired {
		return errors.New("owner witness did not prove exact v2 physical stop, opaque removal, retirement, and durable clear")
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) validateNativeTargetSummary() error {
	if witness.summary.Target.PID <= 0 || witness.summary.Target.Identity == "" || !witness.summary.Target.PIDFDVerified ||
		!witness.summary.Target.SamePIDExec || witness.summary.Target.UserNamespace.Device == 0 || witness.summary.Target.UserNamespace.Inode == 0 ||
		witness.summary.Target.NetworkNamespace.Device == 0 || witness.summary.Target.NetworkNamespace.Inode == 0 ||
		witness.summary.Owners.Gate.PID != witness.summary.Target.PID || witness.summary.Owners.Gate.Identity != witness.summary.Target.Identity {
		return errors.New("positive owner witness lacks the exact same-PID B pidfd/namespace/leaf target evidence")
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) normalizeStageReplayTarget() {
	if witness.request.Case != "stage_replay" {
		return
	}
	switch witness.summary.NativeReleaseState {
	case linuxV2NativeWitnessNativeReleaseNotReleased:
		witness.summary.Target = linuxV2NativeWitnessTarget{}
	case linuxV2NativeWitnessNativeReleaseReleased:
		// Keep the positive peer evidence copied from its durable stage marker.
	case linuxV2NativeWitnessNativeReleaseUnknown:
		// A journal PID may be the same A gate before or after exec; never erase
		// it just because the post-Runner marker is absent.
	}
}

func linuxV2NativeWitnessTargetHasBPeerEvidence(target linuxV2NativeWitnessTarget) bool {
	return target.PIDFDVerified || target.HostUID != 0 || target.UserNamespace.Device != 0 || target.UserNamespace.Inode != 0 ||
		target.NetworkNamespace.Device != 0 || target.NetworkNamespace.Inode != 0 || target.SamePIDExec
}

func (witness *linuxV2NativeWitnessRun) summarizeLiveJournal(journal state.RunJournal) error {
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	if journal.Key() != key || !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return errors.New("owner witness stage readback differs from the exact RunKey/fence")
	}
	witness.mu.Lock()
	defer witness.mu.Unlock()
	witness.fillSummaryFromJournal(journal)
	return nil
}

func (witness *linuxV2NativeWitnessRun) summarizeJournal(journal state.RunJournal, recovered bool) error {
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	if journal.Key() != key || !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return errors.New("final owner witness journal differs from the exact RunKey/fence")
	}
	witness.mu.Lock()
	defer witness.mu.Unlock()
	witness.fillSummaryFromJournal(journal)
	if witness.summary.Release.ClearPersisted && !journal.HasProcessDetails() && journal.ContainmentCgroup == nil &&
		journal.ContainmentHandoff == nil && journal.ContainmentAuthority == nil {
		witness.summary.Release.AnchorRetired = recovered || witness.summary.Release.AnchorRetired
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) summarizeResponseLost(store journalStore, after string) error {
	if witness == nil || store == nil || witness.request.Case != "stage_replay" {
		return errors.New("response-loss summary requires an exact StageReplay Store")
	}
	witness.mu.Lock()
	helperDropObserved := witness.summary.HelperDropObserved
	helperDropOperation := witness.summary.HelperDropOperation
	witness.mu.Unlock()
	localDrop := witness.request.DropAckAfter != "" && witness.request.DropAckAfter == after &&
		linuxV2NativeWitnessAckLossSupported(after) && !helperDropObserved
	helperDrop := witness.request.DropAckAfter == "" && helperDropObserved &&
		helperDropOperation == after && linuxV2NativeWitnessHelperDropSupported(after)
	if !localDrop && !helperDrop {
		return errors.New("response-loss summary does not match an exact selected App or helper response")
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	journal, err := store.LoadJournal(key)
	if err != nil || !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return errors.Join(errors.New("read exact RunJournal for response-loss summary"), err)
	}
	if err := witness.summarizeJournal(journal, false); err != nil {
		return err
	}
	witness.summary.Outcome = "unresolved"
	witness.summary.RecoveryState = "unresolved"
	witness.summary.JournalUnproven = true
	witness.summary.FailureCategory = "response_lost"
	witness.summary.ResponseLostAfter = after
	if err := witness.restoreStageMarkers(); err != nil {
		return err
	}
	witness.normalizeStageReplayTarget()
	return nil
}

func (witness *linuxV2NativeWitnessRun) fillSummaryFromJournal(journal state.RunJournal) {
	summary := &witness.summary
	if journal.ContainmentCgroup != nil {
		reservation := journal.ContainmentCgroup
		summary.Stages.ReservationDurable = true
		summary.Stages.CreateStarted = reservation.CreateStarted
		summary.Owners.Anchor = linuxV2NativeWitnessProcess{PID: reservation.Anchor.PID, Identity: reservation.Anchor.Identity}
		if reservation.Helper != nil {
			summary.Owners.Helper = linuxV2NativeWitnessProcess{PID: reservation.Helper.PID, Identity: reservation.Helper.Identity}
			summary.Stages.HelperBound = true
		}
		if reservation.Launcher != nil {
			summary.Owners.Launcher = linuxV2NativeWitnessProcess{PID: reservation.Launcher.PID, Identity: reservation.Launcher.Identity}
			summary.Stages.LauncherBound = true
		}
		if reservation.Gate != nil {
			summary.Owners.Gate = linuxV2NativeWitnessProcess{PID: reservation.Gate.Process.PID, Identity: reservation.Gate.Process.Identity}
			summary.Stages.GateBound = true
		}
		if reservation.LeafIdentity != nil {
			summary.Leaf = linuxV2NativeWitnessLeafFromIdentity(*reservation.LeafIdentity)
			summary.Stages.LeafBound = true
		}
	}
	if journal.ContainmentHandoff != nil {
		handoff := journal.ContainmentHandoff
		summary.Stages.HandoffPrepared = true
		summary.Owners.Helper = linuxV2NativeWitnessProcess{PID: handoff.SupervisorPID, Identity: handoff.SupervisorIdentity}
		summary.Owners.Anchor = linuxV2NativeWitnessProcess{PID: handoff.AnchorPID, Identity: handoff.AnchorIdentity}
		summary.Owners.Launcher = linuxV2NativeWitnessProcess{PID: handoff.LauncherPID, Identity: handoff.LauncherIdentity}
		summary.Owners.Gate = linuxV2NativeWitnessProcess{PID: handoff.TargetPID, Identity: handoff.TargetIdentity}
		summary.Target.PID, summary.Target.Identity = handoff.TargetPID, handoff.TargetIdentity
		if handoff.CgroupIdentity != nil {
			summary.Leaf = linuxV2NativeWitnessLeafFromIdentity(*handoff.CgroupIdentity)
		}
	}
	if journal.ContainmentAuthority != nil {
		owner := journal.ContainmentAuthority
		summary.Stages.HandoffCommitted = owner.Version == authority.SupervisorVersionV2
		summary.Owners.Helper = linuxV2NativeWitnessProcess{PID: owner.SupervisorPID, Identity: owner.SupervisorIdentity}
		summary.Owners.Anchor = linuxV2NativeWitnessProcess{PID: owner.AnchorPID, Identity: owner.AnchorIdentity}
		summary.Owners.Launcher = linuxV2NativeWitnessProcess{PID: owner.LauncherPID, Identity: owner.LauncherIdentity}
		summary.Owners.Gate = linuxV2NativeWitnessProcess{PID: owner.TargetPID, Identity: owner.TargetIdentity}
		summary.Target.PID, summary.Target.Identity = owner.TargetPID, owner.TargetIdentity
		if owner.CgroupIdentity != nil {
			summary.Leaf = linuxV2NativeWitnessLeafFromIdentity(*owner.CgroupIdentity)
		}
		if owner.StopReceipt != nil {
			linuxV2NativeWitnessSummarizeStop(&summary.Stop, *owner.StopReceipt)
			if owner.StopReceipt.LinuxProof != nil {
				summary.Owners.Reaper = linuxV2NativeWitnessProcess{
					PID: owner.StopReceipt.LinuxProof.Reaper.PID, Identity: owner.StopReceipt.LinuxProof.Reaper.Identity,
				}
			}
		}
	}
	if journal.ContainmentCgroupReleaseProof != nil {
		proof := journal.ContainmentCgroupReleaseProof
		summary.Stages.ReservationDurable = true
		summary.Stages.CreateStarted = true
		summary.Stages.LeafBound = proof.CgroupIdentity != nil
		summary.Stages.HelperBound = proof.SupervisorPID > 0
		summary.Stages.LauncherBound = proof.LauncherPID > 0
		summary.Stages.GateBound = proof.TargetPID > 0
		summary.Stages.HandoffPrepared = true
		summary.Target.PID, summary.Target.Identity = proof.TargetPID, proof.TargetIdentity
		summary.Owners.Anchor = linuxV2NativeWitnessProcess{PID: proof.AnchorPID, Identity: proof.AnchorIdentity}
		summary.Owners.Helper = linuxV2NativeWitnessProcess{PID: proof.SupervisorPID, Identity: proof.SupervisorIdentity}
		summary.Owners.Launcher = linuxV2NativeWitnessProcess{PID: proof.LauncherPID, Identity: proof.LauncherIdentity}
		summary.Owners.Gate = linuxV2NativeWitnessProcess{PID: proof.TargetPID, Identity: proof.TargetIdentity}
		if proof.CgroupIdentity != nil {
			summary.Leaf = linuxV2NativeWitnessLeafFromIdentity(*proof.CgroupIdentity)
		}
		removed := proof.LeafDisposition == authority.LinuxCgroupLeafRemoved || proof.LeafDisposition == authority.LinuxCgroupLeafAbsentAfterReceipt
		summary.Leaf.Removed = removed
		summary.Release = linuxV2NativeWitnessRelease{
			Version: proof.Version, LeafDisposition: proof.LeafDisposition,
			OpaquePlatformRelease: proof.Validate() == nil,
			LeafRemoved:           removed, ClearPersisted: true,
		}
		if proof.StopReceipt != nil {
			linuxV2NativeWitnessSummarizeStop(&summary.Stop, *proof.StopReceipt)
			if proof.StopReceipt.LinuxProof != nil {
				summary.Owners.Reaper = linuxV2NativeWitnessProcess{
					PID: proof.StopReceipt.LinuxProof.Reaper.PID, Identity: proof.StopReceipt.LinuxProof.Reaper.Identity,
				}
			}
		}
		if proof.LauncherExit != nil {
			summary.Stop.LauncherExit = linuxV2NativeWitnessExit{
				PID: proof.LauncherExit.Process.PID, Identity: proof.LauncherExit.Process.Identity,
				Waited: proof.LauncherExit.Waited, Reaped: proof.LauncherExit.Reaped,
			}
		}
		summary.Stages.StopReceiptDurable = proof.StopReceipt != nil
		summary.Stages.LeafRemoved = removed
		summary.Stages.JournalCleared = !journal.HasProcessDetails() && journal.ContainmentCgroup == nil &&
			journal.ContainmentAuthority == nil && journal.ContainmentHandoff == nil
		summary.Release.ClearPersisted = summary.Stages.JournalCleared
	}
	if journal.ContainmentCgroupPreGateReleaseProof != nil {
		proof := journal.ContainmentCgroupPreGateReleaseProof
		receipt := proof.Receipt
		physical := receipt.Proof
		summary.Stages.ReservationDurable = true
		summary.Stages.CreateStarted = true
		summary.Stages.LeafBound = true
		summary.Stages.HelperBound = true
		summary.Stages.LauncherBound = true
		summary.Stages.StopReceiptDurable = true
		summary.Stages.LeafRemoved = proof.LeafDisposition == authority.LinuxCgroupLeafRemoved ||
			proof.LeafDisposition == authority.LinuxCgroupLeafAbsentAfterReceipt
		summary.Stages.JournalCleared = journal.ContainmentCgroup == nil && !journal.HasProcessDetails() &&
			journal.ContainmentHandoff == nil && journal.ContainmentAuthority == nil
		summary.Owners.Anchor = linuxV2NativeWitnessProcess{PID: receipt.Anchor.PID, Identity: receipt.Anchor.Identity}
		summary.Owners.Helper = linuxV2NativeWitnessProcess{PID: receipt.Helper.PID, Identity: receipt.Helper.Identity}
		summary.Owners.Launcher = linuxV2NativeWitnessProcess{PID: receipt.Launcher.PID, Identity: receipt.Launcher.Identity}
		summary.Owners.Reaper = linuxV2NativeWitnessProcess{PID: physical.Reaper.PID, Identity: physical.Reaper.Identity}
		summary.Leaf = linuxV2NativeWitnessLeafFromIdentity(receipt.CgroupIdentity)
		summary.Leaf.Removed = summary.Stages.LeafRemoved
		summary.Stop = linuxV2NativeWitnessStop{
			ReceiptVersion: receipt.Version, ReceiptStatus: "pre_gate_stopped", ProofKind: physical.Kind,
			Issuer:           linuxV2NativeWitnessProcess{PID: physical.Issuer.PID, Identity: physical.Issuer.Identity},
			Reaper:           linuxV2NativeWitnessProcess{PID: physical.Reaper.PID, Identity: physical.Reaper.Identity},
			KillAcknowledged: physical.CgroupKillAcknowledged, PopulatedZero: physical.CgroupPopulatedZero,
			NoMigrationObserved: physical.NoMigrationObserved, ProducerFenced: physical.ProducerFenced,
			DescendantsReaped: physical.DescendantsReaped,
			LauncherExit: linuxV2NativeWitnessExit{
				PID: physical.LauncherExit.Process.PID, Identity: physical.LauncherExit.Process.Identity,
				Waited: physical.LauncherExit.Waited, Reaped: physical.LauncherExit.Reaped,
			},
		}
		if physical.HelperExit != nil {
			exit := linuxV2NativeWitnessExit{
				PID: physical.HelperExit.Process.PID, Identity: physical.HelperExit.Process.Identity,
				Waited: physical.HelperExit.Waited, Reaped: physical.HelperExit.Reaped,
			}
			summary.Stop.HelperExit = &exit
		}
		summary.Release = linuxV2NativeWitnessRelease{
			Version: proof.Version, LeafDisposition: proof.LeafDisposition,
			OpaquePlatformRelease: proof.Validate() == nil,
			LeafRemoved:           summary.Stages.LeafRemoved, ClearPersisted: summary.Stages.JournalCleared,
		}
	}
	if journal.ContainmentCgroup != nil && journal.ContainmentCgroup.AbortProof != nil && !journal.LinuxCloneAbortPending {
		proof := journal.ContainmentCgroup.AbortProof
		summary.NoTargetAbort = true
		summary.Release.Version = proof.Version
		summary.Release.LeafDisposition = proof.LeafDisposition
		summary.Release.LeafRemoved = proof.LeafDisposition == authority.LinuxCgroupAbortLeafRemovedEmpty ||
			proof.LeafDisposition == authority.LinuxCgroupAbortLeafAbsentAfterRmdir
	}
	if journal.LinuxCloneAbortProof != nil && !journal.LinuxCloneAbortPending && journal.ContainmentCgroupReleaseProof == nil &&
		journal.ContainmentCgroupPreGateReleaseProof == nil {
		summary.NoTargetAbort = true
		if abort := journal.LinuxCloneAbortProof.CgroupAbortProof; abort != nil {
			summary.Release.Version = abort.Version
			summary.Release.LeafDisposition = abort.LeafDisposition
			summary.Release.LeafRemoved = abort.LeafDisposition == authority.LinuxCgroupAbortLeafRemovedEmpty ||
				abort.LeafDisposition == authority.LinuxCgroupAbortLeafAbsentAfterRmdir
		}
	}
	if journal.LinuxCloneIntent != nil {
		encoded, _ := json.Marshal(journal.LinuxCloneIntent)
		digest := sha256.Sum256(encoded)
		summary.Clone.IntentSHA256 = hex.EncodeToString(digest[:])
	}
	if journal.LinuxCloneSeedReceipt != nil {
		summary.Clone.SeedDigest = journal.LinuxCloneSeedReceipt.Digest
	}
	if journal.LinuxCloneCheckoutReceipt != nil {
		receipt := journal.LinuxCloneCheckoutReceipt
		summary.Clone.CheckoutReady = true
		summary.Clone.CheckoutDevice = receipt.TargetDevice
		summary.Clone.CheckoutInode = receipt.TargetInode
		summary.Stages.CheckoutReady = true
	}
	if len(journal.ProviderActionIntents) > 0 {
		summary.ProviderAction.Attempted = true
		summary.ProviderAction.CompletedCount = 0
		summary.ProviderAction.Outcome = ""
		for _, intent := range journal.ProviderActionIntents {
			if intent.Operation != "resource.sync" || intent.ResourceID != witness.request.Subject.ResourceID {
				summary.ProviderAction.Outcome = "unexpected"
				continue
			}
			if intent.Outcome == state.ProviderActionOutcomeSucceeded {
				summary.ProviderAction.CompletedCount++
				summary.ProviderAction.Outcome = state.ProviderActionOutcomeSucceeded
			} else if summary.ProviderAction.Outcome == "" || intent.Outcome == state.ProviderActionOutcomeUnknown {
				summary.ProviderAction.Outcome = intent.Outcome
			}
		}
	}
	if witness.peer != nil {
		summary.Target.PID = witness.peer.PID
		summary.Target.Identity = witness.peer.Identity
		summary.Target.PIDFDVerified = witness.peer.PIDFD != nil
		summary.Target.UserNamespace = linuxV2NativeWitnessNamespace{
			Device: witness.peer.UserNamespace.Device, Inode: witness.peer.UserNamespace.Inode,
		}
		summary.Target.HostUID = witness.ownerConfig.BUID
		summary.Target.SamePIDExec = summary.Target.PID > 0 && summary.Target.PID == summary.Owners.Gate.PID &&
			summary.Target.Identity == summary.Owners.Gate.Identity
	}
	summary.WorkspaceRecoveryRequired = journal.WorkspaceRecoveryRequired
	summary.WorkspaceJournalCleared = !journal.WorkspaceRecoveryRequired && journal.WorkspacePath == "" &&
		journal.LinuxCloneIntent == nil
	switch {
	case summary.Release.ClearPersisted:
		if hasPendingLinuxV2Containment(journal) || journal.ContainmentUnproven || journal.LinuxCloneAbortPending {
			summary.RecoveryState = "unresolved"
			summary.JournalUnproven = true
		} else if journal.ContainmentCgroupPreGateReleaseProof != nil {
			summary.JournalUnproven = false
			summary.RecoveryState = "pre_gate_released"
		} else {
			summary.JournalUnproven = false
			summary.RecoveryState = "released"
		}
	case summary.NoTargetAbort:
		if hasPendingLinuxV2Containment(journal) || journal.ContainmentUnproven || journal.LinuxCloneAbortPending {
			summary.RecoveryState = "unresolved"
			summary.JournalUnproven = true
		} else {
			summary.JournalUnproven = false
			summary.RecoveryState = "aborted_no_target"
		}
	case journal.LinuxCloneIntent == nil && journal.ContainmentCgroup == nil && journal.ContainmentHandoff == nil &&
		journal.ContainmentAuthority == nil && !journal.HasProcessDetails() && !journal.ContainmentUnproven:
		summary.JournalUnproven = false
		summary.RecoveryState = "no_native_effects"
	case hasPendingLinuxV2Containment(journal) || journal.ContainmentUnproven || journal.LinuxCloneAbortPending ||
		journal.LinuxCloneIntent != nil && journal.LinuxCloneAbortProof == nil && journal.LinuxClonePromotionReceipt == nil:
		summary.RecoveryState = "unresolved"
		summary.JournalUnproven = true
	}
	if witness.peer != nil {
		summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseReleased
	} else if summary.NativeReleaseState == linuxV2NativeWitnessNativeReleaseUnknown {
		switch {
		case summary.NoTargetAbort || journal.ContainmentCgroupPreGateReleaseProof != nil:
			summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
		case journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Version == authority.SupervisorHandoffVersionV2 &&
			journal.ContainmentAuthority == nil:
			summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
		case journal.ContainmentCgroup != nil && journal.ContainmentHandoff == nil && journal.ContainmentAuthority == nil:
			summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
		case summary.RecoveryState == "no_native_effects":
			summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
		}
	}
	if witness.child != nil {
		copy := *witness.child
		if summary.Stop.DescendantsReaped && summary.Owners.Reaper.PID == summary.Owners.Anchor.PID &&
			summary.Owners.Reaper.Identity == summary.Owners.Anchor.Identity {
			copy.AnchorReaped = true
		}
		summary.DetachedChild = &copy
	}
	witness.stages = mergeLinuxV2NativeWitnessStages(witness.stages, summary.Stages)
	summary.Stages = witness.stages
}

func mergeLinuxV2NativeWitnessStages(left, right linuxV2NativeWitnessStages) linuxV2NativeWitnessStages {
	return linuxV2NativeWitnessStages{
		ReservationDurable: left.ReservationDurable || right.ReservationDurable,
		CreateStarted:      left.CreateStarted || right.CreateStarted,
		LeafBound:          left.LeafBound || right.LeafBound,
		HelperBound:        left.HelperBound || right.HelperBound,
		LauncherBound:      left.LauncherBound || right.LauncherBound,
		GateBound:          left.GateBound || right.GateBound,
		HandoffPrepared:    left.HandoffPrepared || right.HandoffPrepared,
		HandoffCommitted:   left.HandoffCommitted || right.HandoffCommitted,
		InitialLeaseAcked:  left.InitialLeaseAcked || right.InitialLeaseAcked,
		CheckoutReady:      left.CheckoutReady || right.CheckoutReady,
		NativeReleased:     left.NativeReleased || right.NativeReleased,
		NativeTurnStarted:  left.NativeTurnStarted || right.NativeTurnStarted,
		StopReceiptDurable: left.StopReceiptDurable || right.StopReceiptDurable,
		LeafRemoved:        left.LeafRemoved || right.LeafRemoved,
		JournalCleared:     left.JournalCleared || right.JournalCleared,
		DetachedChildLive:  left.DetachedChildLive || right.DetachedChildLive,
	}
}

func linuxV2NativeWitnessLeafFromIdentity(identity authority.LinuxCgroupIdentity) linuxV2NativeWitnessLeaf {
	nameHash := sha256.Sum256([]byte(identity.LeafName))
	return linuxV2NativeWitnessLeaf{
		Version: identity.Version, ParentMountID: identity.Parent.MountID,
		ParentDevice: identity.Parent.Device, ParentInode: identity.Parent.Inode,
		Device: identity.LeafDevice, Inode: identity.LeafInode,
		NameSHA256: hex.EncodeToString(nameHash[:]),
	}
}

func linuxV2NativeWitnessSummarizeStop(output *linuxV2NativeWitnessStop, receipt authority.StopReceipt) {
	if output == nil {
		return
	}
	output.ReceiptVersion = receipt.Version
	output.ReceiptStatus = receipt.Status
	if receipt.LinuxProof == nil {
		return
	}
	proof := receipt.LinuxProof
	output.ProofKind = proof.Kind
	output.Issuer = linuxV2NativeWitnessProcess{PID: proof.Issuer.PID, Identity: proof.Issuer.Identity}
	output.Reaper = linuxV2NativeWitnessProcess{PID: proof.Reaper.PID, Identity: proof.Reaper.Identity}
	output.KillAcknowledged = proof.CgroupKillAcknowledged
	output.PopulatedZero = proof.CgroupPopulatedZero
	output.NoMigrationObserved = proof.NoMigrationObserved
	output.ProducerFenced = proof.ProducerFenced
	output.DescendantsReaped = proof.DescendantsReaped
	output.LauncherExit = linuxV2NativeWitnessExit{
		PID: proof.LauncherExit.Process.PID, Identity: proof.LauncherExit.Process.Identity,
		Waited: proof.LauncherExit.Waited, Reaped: proof.LauncherExit.Reaped,
	}
	output.GateExit = linuxV2NativeWitnessExit{
		PID: proof.GateExit.Process.PID, Identity: proof.GateExit.Process.Identity,
		Waited: proof.GateExit.Waited, Reaped: proof.GateExit.Reaped,
	}
	if proof.HelperExit != nil {
		exit := linuxV2NativeWitnessExit{
			PID: proof.HelperExit.Process.PID, Identity: proof.HelperExit.Process.Identity,
			Waited: proof.HelperExit.Waited, Reaped: proof.HelperExit.Reaped,
		}
		output.HelperExit = &exit
	}
}

func writeLinuxV2NativeWitnessSummary(output io.Writer, summary linuxV2NativeWitnessSummary) error {
	if output == nil {
		return errors.New("owner witness output writer is nil")
	}
	encoder := json.NewEncoder(output)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(summary); err != nil {
		return fmt.Errorf("encode redacted owner witness summary: %w", err)
	}
	return nil
}

// A refusal document carries identity fields and the refusal code only: it may
// record why it refused, never an outcome, receipt or release it did not observe.
type linuxV2NativeWitnessRefusalDocument struct {
	Version                int                              `json:"version"`
	Case                   string                           `json:"case"`
	Harness                string                           `json:"harness"`
	NativeVersion          string                           `json:"native_version"`
	InstalledOwnerVerified bool                             `json:"installed_owner_verified"`
	RunKey                 linuxV2NativeWitnessRunKey       `json:"run_key"`
	Fence                  linuxV2NativeWitnessFenceSummary `json:"fence"`
	Subject                protocol.Subject                 `json:"subject"`
	RecoveryRefusal        linuxV2NativeWitnessRefusal      `json:"recovery_refusal"`
}

func (witness *linuxV2NativeWitnessRun) writeRecoveryRefusal(output io.Writer, refusal linuxV2NativeWitnessRefusal) error {
	witness.mu.Lock()
	document := linuxV2NativeWitnessRefusalDocument{
		Version: witness.summary.Version, Case: witness.summary.Case, Harness: witness.summary.Harness,
		NativeVersion: witness.summary.NativeVersion, InstalledOwnerVerified: witness.summary.InstalledOwnerVerified,
		RunKey: witness.summary.RunKey, Fence: witness.summary.Fence, Subject: witness.summary.Subject,
		RecoveryRefusal: refusal,
	}
	witness.mu.Unlock()
	return writeLinuxV2NativeWitnessRefusal(output, document)
}

func writeLinuxV2NativeWitnessRefusal(output io.Writer, document linuxV2NativeWitnessRefusalDocument) error {
	if output == nil {
		return errors.New("owner witness refusal output writer is nil")
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(document); err != nil {
		return fmt.Errorf("encode redacted owner witness refusal: %w", err)
	}
	if err := validateLinuxV2NativeWitnessRefusalDocument(encoded.Bytes()); err != nil {
		return err
	}
	if _, err := output.Write(encoded.Bytes()); err != nil {
		return fmt.Errorf("write redacted owner witness refusal: %w", err)
	}
	return nil
}

func validateLinuxV2NativeWitnessRefusalDocument(raw []byte) error {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		return fmt.Errorf("decode owner witness refusal document: %w", err)
	}
	identityFields := []string{
		"version", "case", "harness", "native_version", "installed_owner_verified", "run_key", "fence", "subject",
		"recovery_refusal",
	}
	allowed := make(map[string]bool, len(identityFields))
	for _, field := range identityFields {
		allowed[field] = true
		if _, present := document[field]; !present {
			return fmt.Errorf("owner witness refusal document omitted %q", field)
		}
	}
	for field := range document {
		if !allowed[field] {
			return fmt.Errorf("owner witness refusal document exposed a non-identity field %q", field)
		}
	}
	var version int
	if err := json.Unmarshal(document["version"], &version); err != nil || version != 1 {
		return errors.New("owner witness refusal document does not carry the supported identity version")
	}
	var refusal linuxV2NativeWitnessRefusal
	if err := json.Unmarshal(document["recovery_refusal"], &refusal); err != nil {
		return fmt.Errorf("decode owner witness refusal code: %w", err)
	}
	return refusal.Validate()
}

var errLinuxV2NativeWitnessContainmentUnproven = errors.New("owner witness containment is unresolved")

// The acceptance job decides an unresolved stage-replay recovery by the process
// exit status, not only by its response file.
func writeLinuxV2NativeWitnessSummaryAndExit(output io.Writer, summary linuxV2NativeWitnessSummary) error {
	if err := writeLinuxV2NativeWitnessSummary(output, summary); err != nil {
		return err
	}
	if summary.Outcome == "unresolved" {
		return errLinuxV2NativeWitnessContainmentUnproven
	}
	return nil
}
