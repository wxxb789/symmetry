//go:build linux && amd64

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/pi"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
	"golang.org/x/sys/unix"
)

func (witness *linuxV2NativeWitnessRun) prepareClone(
	ctx context.Context,
	daemon *daemon,
	store journalStore,
) (workspace.Prepared, authority.LinuxCloneGrant, linuxV2CloneWorkspace, error) {
	cloneWorkspace, ok := daemon.workspace.(linuxV2CloneWorkspace)
	if !ok {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, errors.New("owner witness workspace lacks the B-owned git_clone_v2 contract")
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	runRef := workspace.RunRef{RunID: key.RunID, Generation: key.Generation}
	intent, err := cloneWorkspace.PlanLinuxCloneIntent(daemon.config.Runtime.Workspace, runRef, witness.request.Subject)
	if err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("plan exact owner witness clone intent: %w", err)
	}
	if err := intent.Validate(); err != nil || intent.RunID != key.RunID || intent.Generation != key.Generation ||
		intent.BindingKey != daemon.config.Runtime.Workspace || intent.ResourceID != witness.request.Subject.ResourceID ||
		intent.BaseCommit != witness.request.Subject.Commit || intent.BaseTreeDigest != witness.request.Subject.TreeDigest {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, errors.Join(errors.New("owner witness clone intent differs from exact RunKey/Subject/runtime"), err)
	}
	callbacks := daemon.linuxCloneJournalCallbacks(key, witness.request.Fence)
	if err := callbacks.Reserve(intent); err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("reserve owner witness clone before source Git effects: %w", err)
	}
	seed, err := cloneWorkspace.PrepareLinuxCloneSeed(ctx, intent)
	if err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("prepare A-owned witness clone seed: %w", err)
	}
	if err := seed.Validate(); err != nil || seed.BaseCommit != intent.BaseCommit {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, errors.Join(errors.New("owner witness seed differs from exact source commit"), err)
	}
	if err := callbacks.BindSeed(intent, seed); err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("bind A-owned witness seed receipt: %w", err)
	}
	grant := authority.LinuxCloneGrant{Intent: intent.Clone(), Seed: seed.Clone()}
	if err := grant.Validate(); err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("validate exact owner witness clone grant: %w", err)
	}
	if _, err := daemon.loadLinuxCloneRunJournal(key, witness.request.Fence, grant, nil); err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("read back exact owner witness clone grant: %w", err)
	}
	prepared, err := cloneWorkspace.PrepareLinuxClone(ctx, grant)
	if err != nil {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, fmt.Errorf("prepare A-side owner witness clone metadata: %w", err)
	}
	if prepared.Path != intent.Target || prepared.BindingKey != intent.BindingKey || prepared.Run != runRef {
		return workspace.Prepared{}, authority.LinuxCloneGrant{}, nil, errors.New("prepared owner witness workspace differs from its exact reserved B target")
	}
	return prepared, grant, cloneWorkspace, nil
}

// The witness wraps the exact execution.Process only for adapters that consume
// harness.StartRequest.StartProcess; the others own their Runner.
func linuxV2NativeWitnessStagesReleaseFromStartProcess(kind harness.Kind) bool {
	return kind == harness.KindCodex || kind == harness.KindClaude
}

func (witness *linuxV2NativeWitnessRun) launchNative(
	ctx context.Context,
	daemon *daemon,
	store journalStore,
	kind harness.Kind,
	profile config.AgentProfile,
	owner linuxV2NativeOwner,
	prepared workspace.Prepared,
	grant authority.LinuxCloneGrant,
) (resultErr error) {
	defer func() {
		if witness.request.DropAckAfter != "" {
			return
		}
		witness.mu.Lock()
		process := witness.process
		witness.mu.Unlock()
		if process != nil {
			// The Runner preserves a positive authenticated helper-drop snapshot
			// across owner close. A missing live Status on a no-drop path is not
			// upgraded into evidence.
			_ = witness.captureHelperDropStatus(store, process)
		}
	}()
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	remaining := time.Until(witness.request.Claim.LeaseExpiresAt)
	claimRemaining := time.Duration(witness.request.Claim.LeaseRemainingMS) * time.Millisecond
	if claimRemaining < remaining {
		remaining = claimRemaining
	}
	remaining -= leaseSafetyMargin
	if remaining <= time.Second {
		return errors.New("authentic Control claim has insufficient lease time for the native witness")
	}
	deadlineAt := time.Now().Add(remaining)
	baseEnvironment, err := execution.BuildEnvironment(profile.EnvAllowlist...)
	if err != nil {
		return errors.New("build explicitly allowlisted witness environment")
	}
	environment, err := mergeEnvironmentOverrides(baseEnvironment, witness.nativeEnvironment)
	if err != nil {
		return fmt.Errorf("merge fixed-B witness environment: %w", err)
	}
	if slices.Contains(profile.EnvAllowlist, linuxV2NativeOwnerWitnessHookEnv) {
		if err := verifyLinuxV2NativeWitnessHookRoot(os.Getenv(linuxV2NativeOwnerWitnessHookEnv), witness.ownerConfig); err != nil {
			return err
		}
	}
	if (witness.request.Case == "helper_sigkill_detached_child" || witness.request.Case == "daemon_sigkill_helper_survives_detached_child") &&
		!slices.Contains(profile.EnvAllowlist, linuxV2NativeOwnerWitnessHookEnv) {
		return errors.New("detached-child witness requires the fixed hook-marker environment allowlist")
	}
	var providerAccess *protocol.ProviderAccess
	if witness.request.Claim.ProviderAccess != nil {
		copy := *witness.request.Claim.ProviderAccess
		copy.Grants = append([]protocol.ProviderGrant(nil), copy.Grants...)
		for index := range copy.Grants {
			copy.Grants[index].Operations = append([]string(nil), copy.Grants[index].Operations...)
		}
		providerAccess = &copy
	}
	var providerBridge *harness.ProviderBridgeLaunch
	bridgeContext := ctx
	if witness.request.Case == "pi_provider_action" {
		bridgeContext = pi.WithProviderBridgeDiagnostics(ctx, key.RunID, key.Generation)
	}
	if providerAccess != nil {
		providerBridge, err = daemon.preparePiProviderBridge(bridgeContext, key, kind, providerAccess)
		if err != nil {
			return errors.New("prepare durable exact-peer Pi provider bridge")
		}
	} else {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_no_provider_access")
	}
	bridgeTransferred := false
	defer func() {
		if providerBridge != nil && !bridgeTransferred {
			closeCtx, cancel := context.WithTimeout(context.Background(), piProviderBridgeCloseTimeout)
			resultErr = errors.Join(resultErr, providerBridge.Lifecycle.Close(closeCtx))
			cancel()
		}
	}()

	callbacks := daemon.linuxV2JournalCallbacks(key, witness.request.Fence)
	if err := witness.wrapLinuxV2Callbacks(daemon, store, &callbacks); err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_journal_callbacks_failed")
		return err
	}
	if err := witness.installCloneCallbacks(daemon, store, grant, &callbacks); err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_clone_callbacks_failed")
		return err
	}
	invocation := execution.Invocation{
		Program: profile.Command, Args: append([]string(nil), profile.Args...),
		Dir: prepared.Path, Env: environment, InitialLeaseDeadlineAt: deadlineAt,
		InitialLeaseSequence: 1, LinuxV2Required: true,
		Recorder: daemon.processRecorder(key, func(pid int, identity string) error {
			return daemon.persistProcessMarker(key, pid, identity, time.Now().UTC())
		}),
	}
	invocation, err = owner.BuildInvocation(ctx, key, witness.request.Fence, invocation, callbacks)
	if err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_invocation_failed")
		return fmt.Errorf("build explicit App-owned Linux v2 witness invocation: %w", err)
	}
	cloneGrant := grant.Clone()
	invocation.LinuxV2.CloneGrant = &cloneGrant
	if err := witness.installRunnerBarrierEnvironment(); err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_runner_barrier_environment_failed")
		return err
	}
	defer witness.restoreRunnerBarrierEnvironment()
	if witness.request.Barrier.HoldAfter == linuxV2NativeWitnessLeaseStage {
		witness.watchRunnerLeaseBarrier(daemon, store)
	}
	adapter, err := daemon.harnessRegistry.Lookup(kind)
	if err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_adapter_lookup_failed")
		return errors.New("lookup configured owner witness native adapter")
	}
	runner := execution.NewRunner()
	daemon.start = witness.makeRunnerStartHook(daemon, store, runner)

	startContext, cancelStart := context.WithDeadline(bridgeContext, deadlineAt)
	defer cancelStart()
	var codexUsageEvents atomic.Uint64
	sink := harness.EventSinkFunc(func(eventContext context.Context, event harness.Event) error {
		if event.Kind == harness.EventUsageObserved {
			codexUsageEvents.Add(1)
		}
		return eventContext.Err()
	})
	startRequest := harness.StartRequest{
		Workspace: prepared.Path, Goal: witness.request.Claim.Work.Goal,
		ProviderAccess: providerAccess, ProviderBridge: providerBridge, Invocation: invocation,
		Grant: harness.NewLaunchGrant(invocation),
	}
	startRequest = harness.PopulateOpencodeRecorderMembers(startRequest)
	if kind == harness.KindPi {
		contextPayload, contextErr := witness.nativeContext()
		if contextErr != nil {
			pi.LogProviderBridgeDecision(bridgeContext, "witness_start_context_failed")
			return contextErr
		}
		startRequest.Context = contextPayload
	}
	if linuxV2NativeWitnessStagesReleaseFromStartProcess(kind) {
		startRequest.StartProcess = func(startContext context.Context, invocation execution.Invocation, sink execution.Sink) (harness.NativeProcess, error) {
			process, startErr := daemon.start(startContext, invocation, sink)
			if process == nil {
				return nil, startErr
			}
			native, ok := process.(harness.NativeProcess)
			if !ok {
				terminateContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = process.Terminate(terminateContext, 0)
				cancel()
				_ = process.Wait()
				return nil, errors.New("native owner witness start returned an incompatible process handle")
			}
			return native, startErr
		}
	}
	pi.LogProviderBridgeDecision(bridgeContext, "witness_adapter_starting")
	session, startErr := adapter.Start(startContext, startRequest, sink)
	if session != nil {
		bridgeTransferred = providerBridge != nil
	}
	closed := false
	closeSession := func() error {
		if session == nil || closed {
			return nil
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		closeErr := session.Close(closeCtx)
		if closeErr == nil {
			closed = true
		}
		return closeErr
	}
	if session != nil {
		defer func() {
			resultErr = errors.Join(resultErr, closeSession())
			if counted, ok := session.(interface{ TurnCounts() pi.TurnCounts }); ok {
				turns := counted.TurnCounts()
				witness.summary.PiTurns = &turns
				fmt.Fprintf(os.Stderr, "Pi native turns: started=%d completed=%d\n", turns.Started, turns.Completed)
			}
		}()
	}
	if startErr != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_adapter_start_failed")
		if witness.request.Case == "wsl2_denial" && witness.summary.FailureCategory == "" {
			witness.setFailureCategory(classifyLinuxV2NativeWitnessPeerDenial(startErr))
		}
		if witness.request.Case != "wsl2_denial" || witness.summary.FailureCategory == "" {
			return fmt.Errorf("start native owner witness transport: %w", startErr)
		}
	}
	if session == nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_adapter_no_session")
		if witness.request.Case == "wsl2_denial" && witness.summary.FailureCategory != "" {
			journal, loadErr := store.LoadJournal(key)
			if loadErr == nil && linuxV2NativeWitnessJournalPhysicallyReleased(journal) {
				return nil
			}
		}
		return errors.New("native owner witness adapter returned no cleanup owner")
	}
	staged, ok := session.(harness.StagedSession)
	if !ok {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_adapter_not_staged")
		return errors.New("native owner witness adapter did not return a staged session")
	}
	if err := witness.driveStagedSession(startContext, cancelStart, bridgeContext, daemon, store, kind, staged, startErr); err != nil {
		return err
	}
	if err := closeSession(); err != nil {
		if witness.request.Case != "wsl2_denial" || witness.summary.FailureCategory == "" {
			return errors.New("close native owner witness through v2 containment")
		}
	}
	witness.mu.Lock()
	process := witness.process
	witness.mu.Unlock()
	if process != nil {
		processResult := process.Wait()
		if processResult.TerminationError != nil || processResult.ContainmentError != nil {
			return errors.New("native owner witness process stop/containment result is unproven")
		}
		if finalizer, ok := process.(ProcessFinalizer); ok {
			if err := finalizer.FinalizeContainment(); err != nil {
				return errors.New("finalize native owner witness containment")
			}
		}
	}
	if witness.request.Case == "wsl2_denial" && witness.summary.FailureCategory == "" {
		return errors.New("WSL2 denial witness did not observe a supported exact peer permission denial")
	}
	if witness.request.Case == "codex_native_turn" {
		waitContext, waitCancel := context.WithTimeout(context.Background(), 15*time.Second)
		result, waitErr := session.Wait(waitContext)
		waitCancel()
		if waitErr != nil {
			return fmt.Errorf("read Codex owner witness task result: %w", waitErr)
		}
		if result.Kind != harness.ResultSucceeded || result.Semantic == nil ||
			result.Semantic.Kind != protocol.TaskResultCandidateCompletion {
			return fmt.Errorf("Codex owner witness result = kind %s semantic %v, want candidate_completion", result.Kind, result.Semantic)
		}
		artifact, readErr := os.ReadFile(filepath.Join(prepared.Path, linuxV2NativeWitnessCodexArtifact))
		if readErr != nil {
			return fmt.Errorf("read Codex owner witness artifact: %w", readErr)
		}
		artifactDigest := sha256.Sum256(artifact)
		witness.summary.Codex = &linuxV2NativeWitnessCodex{
			ResultKind:     string(result.Kind),
			SemanticKind:   string(result.Semantic.Kind),
			ArtifactSHA256: "sha256:" + hex.EncodeToString(artifactDigest[:]),
			UsageEvents:    codexUsageEvents.Load(),
		}
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read physically stopped owner witness RunJournal: %w", err)
	}
	if journal.ContainmentCgroupReleaseProof == nil || journal.ContainmentCgroupReleaseProof.Validate() != nil ||
		journal.ContainmentCgroupReleaseProof.Version != authority.SupervisorHandoffVersionV2 ||
		journal.ContainmentCgroup != nil || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil || journal.HasProcessDetails() {
		return errors.New("owner witness stop lacks the exact cleared v2 release tombstone")
	}
	witness.summary.Release.AnchorRetired = true
	return nil
}

func (witness *linuxV2NativeWitnessRun) makeRunnerStartHook(
	daemon *daemon,
	store journalStore,
	runner execution.Runner,
) func(context.Context, execution.Invocation, execution.Sink) (Process, error) {
	return func(startContext context.Context, runnerInvocation execution.Invocation, sink execution.Sink) (Process, error) {
		process, startErr := runner.Start(startContext, runnerInvocation, sink)
		if process == nil {
			return nil, startErr
		}
		witness.mu.Lock()
		witness.process = process
		witness.mu.Unlock()
		if witness.request.DropAckAfter == "" {
			_ = witness.captureHelperDropStatus(store, process)
		}
		if startErr != nil {
			pid, identity := process.ProcessDetails()
			witness.mu.Lock()
			witness.summary.Target.PID = pid
			witness.summary.Target.Identity = identity
			witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseUnknown
			witness.mu.Unlock()
			if witness.request.Case == "wsl2_denial" {
				witness.setFailureCategory(classifyLinuxV2NativeWitnessPeerDenial(startErr))
			}
			return process, startErr
		}
		witness.mu.Lock()
		barrierErr := witness.runnerBarrierErr
		witness.mu.Unlock()
		if barrierErr != nil {
			witness.mu.Lock()
			witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseUnknown
			witness.mu.Unlock()
			return process, barrierErr
		}
		pid, identity := process.ProcessDetails()
		witness.mu.Lock()
		witness.summary.Target.PID = pid
		witness.summary.Target.Identity = identity
		witness.summary.Target.HostUID = witness.ownerConfig.BUID
		witness.summary.Target.SamePIDExec = pid > 0 && identity != ""
		witness.mu.Unlock()
		networkNamespace, namespaceErr := linuxV2NativeWitnessNetworkNamespace(pid)
		if namespaceErr != nil {
			if witness.request.Case == "wsl2_denial" {
				witness.setFailureCategory(classifyLinuxV2NativeWitnessPeerDenial(namespaceErr))
			}
			stageErr := witness.stage(linuxV2NativeWitnessReleaseStage, daemon, store, true)
			if stageErr != nil {
				return process, stageErr
			}
			return process, errors.New("cannot verify exact native network namespace")
		}
		witness.mu.Lock()
		witness.summary.Target.NetworkNamespace = networkNamespace
		witness.mu.Unlock()
		peer, peerErr := process.DuplicateLinuxV2Peer()
		if peerErr != nil {
			if witness.request.Case == "wsl2_denial" {
				witness.setFailureCategory(classifyLinuxV2NativeWitnessPeerDenial(peerErr))
			}
			stageErr := witness.stage(linuxV2NativeWitnessReleaseStage, daemon, store, true)
			if stageErr != nil {
				return process, stageErr
			}
			return process, errors.New("cannot verify launch-transferred native peer pidfd")
		}
		if peer == nil || peer.PID != pid || peer.Identity != identity || peer.PIDFD == nil ||
			peer.UserNamespace.Device == 0 || peer.UserNamespace.Inode == 0 {
			return process, errors.Join(errors.New("Runner pidfd/user namespace differs from the exact B process marker"), peer.Close())
		}
		witness.mu.Lock()
		witness.peer = peer
		witness.summary.Target = linuxV2NativeWitnessTarget{
			PID: pid, Identity: identity, PIDFDVerified: true, HostUID: witness.ownerConfig.BUID,
			UserNamespace:    linuxV2NativeWitnessNamespace{Device: peer.UserNamespace.Device, Inode: peer.UserNamespace.Inode},
			NetworkNamespace: networkNamespace, SamePIDExec: true,
		}
		witness.mu.Unlock()
		if err := witness.stage(linuxV2NativeWitnessReleaseStage, daemon, store, true); err != nil {
			return process, err
		}
		return process, nil
	}
}

func (witness *linuxV2NativeWitnessRun) driveStagedSession(
	startContext context.Context,
	cancelStart context.CancelFunc,
	bridgeContext context.Context,
	daemon *daemon,
	store journalStore,
	kind harness.Kind,
	staged harness.StagedSession,
	startErr error,
) error {
	if kind == harness.KindOpenCode {
		if startErr != nil {
			return nil
		}
		witness.updateHealth(func(health *linuxV2NativeWitnessHealth) { health.Attempted = true })
		_, openErr := staged.Open(startContext)
		if openErr != nil {
			witness.setFailureCategory(classifyLinuxV2NativeWitnessPeerDenial(openErr))
			if witness.request.Case != "wsl2_denial" || witness.summary.FailureCategory == "" {
				return errors.New("open exact-peer OpenCode owner witness session")
			}
			return nil
		}
		witness.updateHealth(func(health *linuxV2NativeWitnessHealth) {
			health.Healthy = true
			health.PeerVerified = true
			health.NetworkNamespaceVerified = true
			health.NetworkNamespace = witness.summary.Target.NetworkNamespace
			health.PeerPID = witness.summary.Target.PID
			health.PeerIdentity = witness.summary.Target.Identity
		})
		return nil
	}
	if witness.containmentCase() {
		if startErr != nil {
			return errors.New("native containment witness transport failed before native Open")
		}
		if _, err := staged.Open(startContext); err != nil {
			return errors.New("open pinned native owner containment session")
		}
		witness.recordContainmentBoundary()
		return nil
	}
	if startErr != nil {
		return errors.New("Pi owner witness transport failed before native Open")
	}
	if _, err := staged.Open(startContext); err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_pi_open_failed")
		return errors.New("open pinned Pi owner witness RPC session")
	}
	pi.LogProviderBridgeDecision(bridgeContext, "witness_pi_opened")
	witness.startDetachedChildCapture(startContext, daemon, store)
	turnContext, contextErr := witness.nativeContext()
	if contextErr != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_context_failed")
		return contextErr
	}
	turnDone := make(chan error, 1)
	pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_starting")
	go func() {
		turnDone <- staged.StartTurn(startContext, harness.TurnRequest{
			Goal: witness.request.Claim.Work.Goal, Context: turnContext,
		})
	}()
	if witness.request.Barrier.HoldAfter == linuxV2NativeWitnessTurnStage &&
		(witness.request.Case == "helper_sigkill_detached_child" || witness.request.Case == "daemon_sigkill_helper_survives_detached_child") {
		if err := witness.waitForDetachedChild(startContext, daemon, store); err != nil {
			cancelStart()
			return err
		}
	}
	witness.mu.Lock()
	witness.summary.ProviderAction.Attempted = true
	witness.mu.Unlock()
	if err := witness.stage(linuxV2NativeWitnessTurnStage, daemon, store, true); err != nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_stage_failed")
		cancelStart()
		return err
	}
	turnErr := <-turnDone
	crashCase := witness.request.Case == "helper_sigkill_detached_child" || witness.request.Case == "daemon_sigkill_helper_survives_detached_child"
	if turnErr != nil && !crashCase {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_start_failed")
		return fmt.Errorf("run authentic Pi owner witness turn: %w", turnErr)
	}
	if turnErr == nil {
		pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_accepted")
		if err := staged.WaitTurn(startContext); err != nil && !crashCase {
			pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_wait_failed")
			return fmt.Errorf("wait for authentic Pi owner witness turn: %w", err)
		}
		pi.LogProviderBridgeDecision(bridgeContext, "witness_turn_wait_returned")
	}
	return nil
}

var (
	errLinuxV2NativeWitnessContextSubjectHash = errors.New("owner witness native context subject hash")
	errLinuxV2NativeWitnessContextMarshal     = errors.New("owner witness native context marshal")
)

func (witness *linuxV2NativeWitnessRun) nativeContext() (json.RawMessage, error) {
	subjectHash, err := witness.request.Subject.Hash()
	// The subject is validated before the witness runs, so this cannot fire on the real path;
	// failing closed keeps a hash-less, undecodable context from ever reaching the model.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLinuxV2NativeWitnessContextSubjectHash, err)
	}
	encoded, err := json.Marshal(struct {
		Version     int                        `json:"version"`
		Subject     protocol.Subject           `json:"subject"`
		SubjectHash string                     `json:"subject_hash"`
		RunKey      linuxV2NativeWitnessRunKey `json:"run_key"`
	}{Version: 1, Subject: witness.request.Subject, SubjectHash: subjectHash, RunKey: witness.request.RunKey})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLinuxV2NativeWitnessContextMarshal, err)
	}
	return encoded, nil
}

func (witness *linuxV2NativeWitnessRun) startDetachedChildCapture(ctx context.Context, daemon *daemon, store journalStore) {
	if witness.request.Case != "helper_sigkill_detached_child" && witness.request.Case != "daemon_sigkill_helper_survives_detached_child" {
		return
	}
	hookRoot := os.Getenv(linuxV2NativeOwnerWitnessHookEnv)
	go func() {
		timer := time.NewTimer(time.Duration(witness.request.Barrier.TimeoutSeconds) * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(linuxV2NativeOwnerWitnessPoll)
		defer ticker.Stop()
		markerPath := filepath.Join(hookRoot, "post-commit-child.pid")
		for {
			journal, err := store.LoadJournal(state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation})
			if err == nil {
				if leaf := linuxV2NativeWitnessJournalLeaf(journal); leaf != nil {
					child, pidfd, captureErr := captureLinuxV2NativeWitnessChild(markerPath, *leaf)
					if captureErr == nil {
						witness.mu.Lock()
						witness.child = child
						witness.childPIDFD = pidfd
						witness.summary.DetachedChild = child
						witness.mu.Unlock()
						_ = witness.stage(linuxV2NativeWitnessChildStage, daemon, store, false)
						return
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				return
			case <-ticker.C:
			}
		}
	}()
}

func (witness *linuxV2NativeWitnessRun) waitForDetachedChild(ctx context.Context, daemon *daemon, store journalStore) error {
	deadline := time.NewTimer(time.Duration(witness.request.Barrier.TimeoutSeconds) * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(linuxV2NativeOwnerWitnessPoll)
	defer ticker.Stop()
	for {
		witness.mu.Lock()
		child := witness.child
		witness.mu.Unlock()
		if child != nil {
			return witness.stage(linuxV2NativeWitnessTurnStage, daemon, store, true)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for exact B detached-child hook witness: %w", ctx.Err())
		case <-deadline.C:
			return errors.New("B detached-child marker did not become a live pidfd witness before the bound")
		case <-ticker.C:
		}
	}
}

func linuxV2NativeWitnessJournalLeaf(journal state.RunJournal) *authority.LinuxCgroupIdentity {
	if journal.ContainmentCgroup != nil && journal.ContainmentCgroup.LeafIdentity != nil {
		identity := *journal.ContainmentCgroup.LeafIdentity
		return &identity
	}
	if journal.ContainmentHandoff != nil && journal.ContainmentHandoff.CgroupIdentity != nil {
		identity := *journal.ContainmentHandoff.CgroupIdentity
		return &identity
	}
	if journal.ContainmentAuthority != nil && journal.ContainmentAuthority.CgroupIdentity != nil {
		identity := *journal.ContainmentAuthority.CgroupIdentity
		return &identity
	}
	if journal.ContainmentCgroupReleaseProof != nil && journal.ContainmentCgroupReleaseProof.CgroupIdentity != nil {
		identity := *journal.ContainmentCgroupReleaseProof.CgroupIdentity
		return &identity
	}
	return nil
}

func captureLinuxV2NativeWitnessChild(markerPath string, leaf authority.LinuxCgroupIdentity) (*linuxV2NativeWitnessDetachedChild, *os.File, error) {
	if err := validateLinuxV2NativeWitnessPath(markerPath); err != nil {
		return nil, nil, err
	}
	file, err := os.Open(markerPath)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 32 {
		return nil, nil, errors.New("detached-child pid marker is not a bounded regular file")
	}
	contents, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil || len(contents) > 32 {
		return nil, nil, errors.New("detached-child pid marker exceeds its bound")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(contents)))
	if err != nil || pid <= 0 {
		return nil, nil, errors.New("detached-child marker does not contain a positive PID")
	}
	identity, err := platform.ProcessIdentity(pid)
	if err != nil {
		return nil, nil, err
	}
	pidfd, err := openExactLiveLinuxV2WitnessPIDFD(pid, identity, "detached-child")
	if err != nil {
		return nil, nil, err
	}
	parent, processGroup, sessionID, err := linuxV2NativeWitnessProcessGroups(pid)
	if err != nil {
		_ = pidfd.Close()
		return nil, nil, err
	}
	member, err := linuxV2NativeWitnessPIDInLeaf(pid, leaf)
	if err != nil || !member {
		_ = pidfd.Close()
		return nil, nil, errors.Join(errors.New("detached child is not in the exact reserved cgroup leaf"), err)
	}
	return &linuxV2NativeWitnessDetachedChild{
		PID: pid, Identity: identity, ParentPID: parent, ProcessGroup: processGroup,
		SessionID: sessionID, PIDFDVerified: true, LeafMembershipVerified: true,
	}, pidfd, nil
}

func openExactLiveLinuxV2WitnessPIDFD(pid int, identity string, label string) (*os.File, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil, fmt.Errorf("open exact %s pidfd: %w", label, err)
	}
	pidfd := os.NewFile(uintptr(fd), "owner-witness-"+strings.ReplaceAll(label, " ", "-")+"-pidfd")
	if pidfd == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("wrap %s pidfd", label)
	}
	if current, err := platform.ProcessIdentity(pid); err != nil || current != identity {
		_ = pidfd.Close()
		return nil, errors.Join(fmt.Errorf("%s identity changed after pidfd open", label), err)
	}
	var poll [1]unix.PollFd
	poll[0] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
	if _, err := unix.Poll(poll[:], 0); err != nil || poll[0].Revents != 0 {
		_ = pidfd.Close()
		return nil, fmt.Errorf("%s pidfd is not live", label)
	}
	return pidfd, nil
}

func linuxV2NativeWitnessProcessGroups(pid int) (int, int, int, error) {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read detached-child process groups: %w", err)
	}
	closeParen := bytes.LastIndexByte(contents, ')')
	if closeParen < 0 || closeParen+2 >= len(contents) {
		return 0, 0, 0, errors.New("detached-child process stat has no command boundary")
	}
	fields := strings.Fields(string(contents[closeParen+1:]))
	if len(fields) < 4 {
		return 0, 0, 0, errors.New("detached-child process stat lacks PPID/PGRP/SID")
	}
	parent, parentErr := strconv.Atoi(fields[1])
	group, groupErr := strconv.Atoi(fields[2])
	session, sessionErr := strconv.Atoi(fields[3])
	if parentErr != nil || groupErr != nil || sessionErr != nil || parent < 0 || group <= 0 || session <= 0 {
		return 0, 0, 0, errors.New("detached-child PPID/PGRP/SID is invalid")
	}
	return parent, group, session, nil
}

// captureReleasedNativeTarget binds the exact same-PID target the helper's
// accepted RELEASE covers, because a self-owned Runner never exposes a Process.
func (witness *linuxV2NativeWitnessRun) captureReleasedNativeTarget(store journalStore) error {
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read exact RunJournal at the native RELEASE acknowledgement: %w", err)
	}
	if !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return errors.New("native RELEASE acknowledgement journal differs from the exact RunKey/fence")
	}
	authorityValue := journal.ContainmentAuthority
	if !journal.HasProcessDetails() || authorityValue == nil || journal.ContainmentCgroup == nil ||
		journal.ContainmentCgroup.Gate == nil {
		return errors.New("native RELEASE acknowledgement lacks the committed same-PID target")
	}
	pid, identity := journal.PID, journal.ProcessIdentity
	gate := journal.ContainmentCgroup.Gate.Process
	if pid <= 0 || identity == "" || authorityValue.TargetPID != pid || authorityValue.TargetIdentity != identity ||
		gate.PID != pid || gate.Identity != identity {
		return errors.New("native RELEASE acknowledgement target differs from its committed gate identity")
	}
	current, err := platform.ProcessIdentity(pid)
	if err != nil || current != identity {
		return errors.Join(errors.New("released same-PID target creation identity is not the exact RunJournal identity"), err)
	}
	pidfd, err := openExactLiveLinuxV2WitnessPIDFD(pid, identity, "released target")
	if err != nil {
		return err
	}
	userNamespace, err := linuxV2NativeWitnessUserNamespace(pid)
	if err != nil {
		_ = pidfd.Close()
		return err
	}
	networkNamespace, err := linuxV2NativeWitnessNetworkNamespace(pid)
	if err != nil {
		_ = pidfd.Close()
		return err
	}
	witness.mu.Lock()
	previous := witness.peer
	witness.peer = &execution.LinuxV2Peer{
		PID: pid, Identity: identity,
		UserNamespace: platform.LinuxUserNamespaceIdentity{Device: userNamespace.Device, Inode: userNamespace.Inode},
		PIDFD:         pidfd,
	}
	witness.summary.Target = linuxV2NativeWitnessTarget{
		PID: pid, Identity: identity, PIDFDVerified: true, HostUID: witness.ownerConfig.BUID,
		UserNamespace:    userNamespace,
		NetworkNamespace: networkNamespace, SamePIDExec: true,
	}
	witness.mu.Unlock()
	// A daemon.start-launched adapter already holds a peer; retire it with the replacement.
	return previous.Close()
}

func linuxV2NativeWitnessNamespaceStat(pid int, namespace string, nsfs string) (unix.Stat_t, error) {
	if pid <= 0 {
		return unix.Stat_t{}, fmt.Errorf("%s namespace identity requires the exact native PID", namespace)
	}
	var native unix.Stat_t
	if err := unix.Stat(fmt.Sprintf("/proc/%d/ns/%s", pid, nsfs), &native); err != nil {
		return unix.Stat_t{}, fmt.Errorf("stat native %s namespace: %w", namespace, err)
	}
	return native, nil
}

func linuxV2NativeWitnessNetworkNamespace(pid int) (linuxV2NativeWitnessNamespace, error) {
	native, err := linuxV2NativeWitnessNamespaceStat(pid, "network", "net")
	if err != nil {
		return linuxV2NativeWitnessNamespace{}, err
	}
	var local unix.Stat_t
	if err := unix.Stat("/proc/self/ns/net", &local); err != nil {
		return linuxV2NativeWitnessNamespace{}, fmt.Errorf("stat owner network namespace: %w", err)
	}
	if native.Mode&unix.S_IFMT != unix.S_IFREG || local.Mode&unix.S_IFMT != unix.S_IFREG ||
		native.Dev != local.Dev || native.Ino != local.Ino {
		return linuxV2NativeWitnessNamespace{}, errors.New("native process does not retain the exact host network namespace")
	}
	return linuxV2NativeWitnessNamespace{Device: uint64(native.Dev), Inode: native.Ino}, nil
}

func linuxV2NativeWitnessUserNamespace(pid int) (linuxV2NativeWitnessNamespace, error) {
	native, err := linuxV2NativeWitnessNamespaceStat(pid, "user", "user")
	if err != nil {
		return linuxV2NativeWitnessNamespace{}, err
	}
	return linuxV2NativeWitnessUserNamespaceFromStat(native)
}

func linuxV2NativeWitnessUserNamespaceFromStat(native unix.Stat_t) (linuxV2NativeWitnessNamespace, error) {
	if native.Mode&unix.S_IFMT != unix.S_IFREG || native.Dev == 0 || native.Ino == 0 {
		return linuxV2NativeWitnessNamespace{}, errors.New("native process user namespace is not an exact nsfs inode")
	}
	return linuxV2NativeWitnessNamespace{Device: uint64(native.Dev), Inode: native.Ino}, nil
}

func linuxV2NativeWitnessPIDInLeaf(pid int, expected authority.LinuxCgroupIdentity) (bool, error) {
	if pid <= 0 || expected.Validate() != nil {
		return false, errors.New("detached-child leaf membership check is incomplete")
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return false, fmt.Errorf("read detached-child cgroup membership: %w", err)
	}
	want := filepath.Join(expected.Parent.Path, expected.LeafName)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "0::") {
			return strings.TrimPrefix(line, "0::") == want, nil
		}
	}
	return false, errors.New("detached-child has no unified cgroup membership entry")
}

func classifyLinuxV2NativeWitnessPeerDenial(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	permissionDenied := errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) ||
		strings.Contains(message, "operation not permitted") || strings.Contains(message, "permission denied")
	if strings.Contains(message, "pidfd_getfd") && permissionDenied {
		return "pidfd_getfd_denied"
	}
	if strings.Contains(message, "fdinfo") && permissionDenied {
		return "fdinfo_denied"
	}
	if strings.Contains(message, "namespace") && (permissionDenied || strings.Contains(message, "nsfs")) ||
		strings.Contains(message, "nsfs inode") && permissionDenied {
		return "nsfs_namespace_denied"
	}
	return ""
}

func (witness *linuxV2NativeWitnessRun) refreshDetachedChildReaped() {
	witness.mu.Lock()
	defer witness.mu.Unlock()
	if witness.child == nil {
		return
	}
	copy := *witness.child
	copy.AnchorReaped = witness.summary.Stop.DescendantsReaped &&
		witness.summary.Owners.Reaper.PID == witness.summary.Owners.Anchor.PID &&
		witness.summary.Owners.Reaper.Identity != "" &&
		witness.summary.Owners.Reaper.Identity == witness.summary.Owners.Anchor.Identity
	witness.child = &copy
	witness.summary.DetachedChild = &copy
}

type linuxV2NativeWitnessDropStatusReader interface {
	LinuxV2WitnessDropStatus(context.Context) (execution.LinuxV2WitnessDropStatus, error)
}

func (witness *linuxV2NativeWitnessRun) captureHelperDropStatus(store journalStore, process Process) error {
	if witness == nil || store == nil || process == nil || witness.request.DropAckAfter != "" {
		return nil
	}
	reader, ok := process.(linuxV2NativeWitnessDropStatusReader)
	if !ok {
		return nil
	}
	statusContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := reader.LinuxV2WitnessDropStatus(statusContext)
	if err != nil {
		return err
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	if status.RunKey != key || status.Fence != witness.request.Fence || status.Helper.Validate() != nil ||
		status.Observed && !linuxV2NativeWitnessHelperDropSupported(status.Operation) ||
		!status.Observed && status.Operation != "" {
		return errors.New("Runner helper-drop status differs from the exact witness RunKey/fence or operation")
	}
	journal, err := store.LoadJournal(key)
	if err != nil || !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return errors.Join(errors.New("read exact RunJournal for helper-drop status binding"), err)
	}
	expectedHelper, ok := linuxV2NativeWitnessHelperIdentity(journal)
	if !ok || !status.Helper.Equal(expectedHelper) {
		return errors.New("Runner helper-drop status differs from the exact RunJournal helper identity")
	}
	if !status.Observed {
		return nil
	}
	witness.mu.Lock()
	defer witness.mu.Unlock()
	if witness.summary.HelperDropObserved && witness.summary.HelperDropOperation != status.Operation {
		return errors.New("authenticated helper-drop status changed its one-shot operation")
	}
	witness.summary.HelperDropObserved = true
	witness.summary.HelperDropOperation = status.Operation
	if witness.summary.ResponseLostAfter == "" {
		witness.summary.ResponseLostAfter = status.Operation
	}
	return nil
}

func linuxV2NativeWitnessHelperIdentity(journal state.RunJournal) (authority.LinuxCgroupProcessIdentity, bool) {
	if journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Helper != nil {
		return *journal.ContainmentCgroup.Helper, true
	}
	if journal.ContainmentHandoff != nil && journal.ContainmentHandoff.SupervisorPID > 0 && journal.ContainmentHandoff.SupervisorIdentity != "" {
		return authority.LinuxCgroupProcessIdentity{
			PID: journal.ContainmentHandoff.SupervisorPID, Identity: journal.ContainmentHandoff.SupervisorIdentity,
		}, true
	}
	if journal.ContainmentAuthority != nil && journal.ContainmentAuthority.SupervisorPID > 0 && journal.ContainmentAuthority.SupervisorIdentity != "" {
		return authority.LinuxCgroupProcessIdentity{
			PID: journal.ContainmentAuthority.SupervisorPID, Identity: journal.ContainmentAuthority.SupervisorIdentity,
		}, true
	}
	if proof := journal.ContainmentCgroupReleaseProof; proof != nil && proof.SupervisorPID > 0 && proof.SupervisorIdentity != "" {
		return authority.LinuxCgroupProcessIdentity{PID: proof.SupervisorPID, Identity: proof.SupervisorIdentity}, true
	}
	if proof := journal.ContainmentCgroupPreGateReleaseProof; proof != nil && proof.Receipt.Helper.Validate() == nil {
		return proof.Receipt.Helper, true
	}
	return authority.LinuxCgroupProcessIdentity{}, false
}
