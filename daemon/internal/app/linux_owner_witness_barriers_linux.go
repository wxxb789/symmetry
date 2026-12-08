//go:build linux && amd64

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

type linuxV2NativeWitnessBarriers struct {
	request  linuxV2NativeWitnessBarrier
	caseName string
	runKey   linuxV2NativeWitnessRunKey
	aUID     uint32
	mu       sync.Mutex
	held     bool
}

var linuxV2NativeWitnessRunnerEnvironment sync.Mutex

func newLinuxV2NativeWitnessBarriers(request linuxV2NativeWitnessRequest, owner linuxgate.OwnerConfig) (*linuxV2NativeWitnessBarriers, error) {
	path := request.Barrier.Directory
	if err := validateLinuxV2NativeWitnessPath(path); err != nil {
		return nil, fmt.Errorf("validate witness barrier directory: %w", err)
	}
	if err := verifyLinuxWitnessPathAncestors(filepath.Join(path, ".stage"), owner.AUID); err != nil {
		return nil, fmt.Errorf("verify owner witness barrier parent chain: %w", err)
	}
	info, err := linuxpreflight.LstatCanonicalPath(path)
	if err != nil {
		return nil, fmt.Errorf("inspect witness barrier directory: %w", err)
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.IsDir() || identity.UID != uint32(os.Geteuid()) || identity.Mode&07777 != 0o700 {
		return nil, errors.New("witness barrier directory must be A-owned mode 0700")
	}
	return &linuxV2NativeWitnessBarriers{
		request: request.Barrier, caseName: request.Case, runKey: request.RunKey, aUID: owner.AUID,
	}, nil
}

func (barrier *linuxV2NativeWitnessBarriers) ensureFresh() error {
	entries, err := os.ReadDir(barrier.request.Directory)
	if err != nil {
		return fmt.Errorf("list fresh witness barrier directory: %w", err)
	}
	if len(entries) != 0 {
		return errors.New("fresh witness barrier directory must be empty")
	}
	if barrier.request.ReleaseFile != "" {
		if _, err := os.Lstat(barrier.request.ReleaseFile); !errors.Is(err, os.ErrNotExist) {
			return errors.New("fresh witness release marker already exists or cannot be inspected")
		}
	}
	return nil
}

// linkLinuxV2NativeWitnessStageMarker publishes one redacted stage marker as a
// single visible state change: the external owner-witness harness
// (waitLinuxV2OwnerWitnessStage) polls the stage path, decodes the first
// readable document, and reports a decode failure or field mismatch as a hard
// error, so the create-then-write sequence this replaced exposed an empty or
// truncated document to that poll. The document is assembled in a temporary
// file in the witness directory and linked into place, which keeps the
// exact-replay contract the O_EXCL create provided: an existing destination
// (a symlink included) fails with an exist error and is never replaced, and
// neither the temporary name nor the link target is ever followed, because
// O_EXCL fails on a planted symlink and link never follows one.
func linkLinuxV2NativeWitnessStageMarker(path string, contents []byte) error {
	temporaryPath, err := assembleLinuxWitnessMarkerFile(path, contents)
	if err != nil {
		return err
	}
	linkErr := os.Link(temporaryPath, path)
	if removeErr := os.Remove(temporaryPath); linkErr == nil {
		linkErr = removeErr
	}
	return linkErr
}

// readLinuxV2NativeWitnessStageMarkerReplay reads an existing stage marker for
// the exact-replay comparison without following a symlink at the destination,
// the posture the create step used to provide.
func readLinuxV2NativeWitnessStageMarkerReplay(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "owner-witness-stage-replay")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("wrap owner witness stage replay marker")
	}
	defer file.Close()
	return io.ReadAll(file)
}

func (barrier *linuxV2NativeWitnessBarriers) stage(ctx context.Context, marker linuxV2NativeWitnessStageMarker, hold bool) error {
	if ctx == nil || marker.Stage == "" || marker.Case != barrier.caseName || marker.RunKey != barrier.runKey {
		return errors.New("witness stage marker does not match its exact case and RunKey")
	}
	encoded, err := json.Marshal(marker)
	if err != nil {
		return errors.New("encode redacted owner witness stage marker")
	}
	path := filepath.Join(barrier.request.Directory, marker.Stage+".json")
	err = linkLinuxV2NativeWitnessStageMarker(path, encoded)
	if errors.Is(err, os.ErrExist) {
		previous, readErr := readLinuxV2NativeWitnessStageMarkerReplay(path)
		if readErr != nil || !bytes.Equal(previous, encoded) {
			return errors.New("existing owner witness stage marker differs from exact replay")
		}
	} else if err != nil {
		return fmt.Errorf("create redacted owner witness stage marker: %w", err)
	} else if err := syncLinuxV2NativeWitnessDirectory(barrier.request.Directory); err != nil {
		return err
	}
	if !hold || barrier.request.HoldAfter != marker.Stage {
		return nil
	}
	barrier.mu.Lock()
	if barrier.held {
		barrier.mu.Unlock()
		return nil
	}
	barrier.held = true
	barrier.mu.Unlock()
	return barrier.waitRelease(ctx)
}

func (barrier *linuxV2NativeWitnessBarriers) waitRelease(ctx context.Context) error {
	if barrier.request.ReleaseFile == "" {
		return errors.New("held witness stage has no release file")
	}
	timer := time.NewTimer(time.Duration(barrier.request.TimeoutSeconds) * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(linuxV2NativeOwnerWitnessPoll)
	defer ticker.Stop()
	for {
		fd, err := unix.Open(barrier.request.ReleaseFile, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err == nil {
			file := os.NewFile(uintptr(fd), "owner-witness-release")
			if file == nil {
				_ = unix.Close(fd)
				return errors.New("wrap owner witness release marker")
			}
			contents, readErr := io.ReadAll(io.LimitReader(file, 16))
			stat, statErr := file.Stat()
			closeErr := file.Close()
			if readErr != nil || statErr != nil || closeErr != nil || stat == nil || !stat.Mode().IsRegular() || string(contents) != "release\n" {
				return errors.New("witness release marker is not the exact bounded root-controlled signal")
			}
			identity, identityErr := linuxpreflight.FileIdentity(stat)
			if identityErr != nil || (identity.UID != 0 && identity.UID != barrier.aUID) ||
				identity.Mode&0022 != 0 {
				return errors.New("witness release marker is not the exact bounded root-controlled signal")
			}
			return nil
		}
		if !errors.Is(err, unix.ENOENT) {
			return errors.New("inspect witness release marker")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("owner witness barrier cancelled: %w", ctx.Err())
		case <-timer.C:
			return errors.New("owner witness release marker did not arrive before its bounded timeout")
		case <-ticker.C:
		}
	}
}

func syncLinuxV2NativeWitnessDirectory(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open witness stage directory for sync: %w", err)
	}
	defer unix.Close(fd)
	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("sync witness stage directory: %w", err)
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) stage(stage string, daemon *daemon, store journalStore, allowHold bool) error {
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read exact RunJournal at owner witness %s barrier: %w", stage, err)
	}
	if err := witness.summarizeLiveJournal(journal); err != nil {
		return err
	}
	if err := witness.setStage(stage); err != nil {
		return err
	}
	witness.mu.Lock()
	marker := linuxV2NativeWitnessStageMarker{
		Version: 1, Case: witness.request.Case, Stage: stage,
		HoldAfter: witness.request.Barrier.HoldAfter, RunKey: witness.request.RunKey,
		NativeReleaseState: witness.summary.NativeReleaseState,
		Target:             witness.summary.Target,
		Owners:             witness.summary.Owners, Leaf: witness.summary.Leaf, Stop: witness.summary.Stop,
		Release: witness.summary.Release,
	}
	if witness.request.DropAckAfter == stage {
		marker.DropAckAfter = stage
	}
	if witness.child != nil {
		copy := *witness.child
		marker.DetachedChild = &copy
	}
	witness.mu.Unlock()
	return witness.barrier.stage(witness.ctx, marker, allowHold)
}

func (witness *linuxV2NativeWitnessRun) setStage(stage string) error {
	witness.mu.Lock()
	defer witness.mu.Unlock()
	switch stage {
	case linuxV2NativeWitnessReserveStage:
		witness.stages.ReservationDurable = true
	case linuxV2NativeWitnessCreateStage:
		witness.stages.CreateStarted = true
	case linuxV2NativeWitnessLeafStage:
		witness.stages.LeafBound = true
	case linuxV2NativeWitnessHelperStage:
		witness.stages.HelperBound = true
	case linuxV2NativeWitnessLauncherStage:
		witness.stages.LauncherBound = true
	case linuxV2NativeWitnessGateStage:
		witness.stages.GateBound = true
	case linuxV2NativeWitnessPrepareStage:
		witness.stages.HandoffPrepared = true
	case linuxV2NativeWitnessCommitStage:
		witness.stages.HandoffCommitted = true
	case linuxV2NativeWitnessLeaseStage:
		witness.stages.InitialLeaseAcked = true
	case linuxV2NativeWitnessCheckoutStage:
		witness.stages.CheckoutReady = true
	case linuxV2NativeWitnessReleaseStage:
		witness.stages.NativeReleased = true
	case linuxV2NativeWitnessTurnStage:
		witness.stages.NativeReleased = true
		witness.stages.NativeTurnStarted = true
	case linuxV2NativeWitnessStopReceiptStage:
		witness.stages.StopReceiptDurable = true
	case linuxV2NativeWitnessLeafRemovedStage:
		witness.stages.LeafRemoved = true
	case linuxV2NativeWitnessClearedStage:
		witness.stages.JournalCleared = true
	case linuxV2NativeWitnessChildStage:
		witness.stages.NativeReleased = true
		witness.stages.DetachedChildLive = true
	default:
		return fmt.Errorf("unknown Linux owner witness stage %q", stage)
	}
	if releaseState, known := linuxV2NativeWitnessStageReleaseState(stage); known {
		witness.summary.NativeReleaseState = releaseState
	}
	witness.summary.Stages = witness.stages
	return nil
}

func (witness *linuxV2NativeWitnessRun) restoreStageMarkers() error {
	journalReleaseState := witness.summary.NativeReleaseState
	releaseStageObserved := false
	heldPreReleaseStageObserved := false
	for _, stage := range []string{
		linuxV2NativeWitnessReserveStage, linuxV2NativeWitnessCreateStage, linuxV2NativeWitnessLeafStage,
		linuxV2NativeWitnessHelperStage, linuxV2NativeWitnessLauncherStage, linuxV2NativeWitnessGateStage,
		linuxV2NativeWitnessPrepareStage, linuxV2NativeWitnessCommitStage, linuxV2NativeWitnessLeaseStage,
		linuxV2NativeWitnessCheckoutStage, linuxV2NativeWitnessReleaseStage, linuxV2NativeWitnessTurnStage,
		linuxV2NativeWitnessStopReceiptStage, linuxV2NativeWitnessLeafRemovedStage, linuxV2NativeWitnessClearedStage,
		linuxV2NativeWitnessChildStage,
	} {
		path := filepath.Join(witness.request.Barrier.Directory, stage+".json")
		contents, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || len(contents) > 64<<10 {
			return errors.New("read existing bounded owner witness stage marker")
		}
		decoder := json.NewDecoder(bytes.NewReader(contents))
		decoder.DisallowUnknownFields()
		var marker linuxV2NativeWitnessStageMarker
		if err := decoder.Decode(&marker); err != nil || requireJSONEOF(decoder) != nil || marker.Version != 1 ||
			marker.Case != witness.request.Case || marker.Stage != stage || marker.RunKey != witness.request.RunKey {
			return errors.New("existing owner witness stage marker differs from the exact request")
		}
		if marker.HoldAfter != "" && marker.HoldAfter != witness.request.Barrier.HoldAfter {
			return errors.New("existing owner witness stage marker belongs to another held boundary")
		}
		if marker.DropAckAfter != "" && (marker.DropAckAfter != stage || marker.HoldAfter != stage ||
			!linuxV2NativeWitnessAckLossSupported(marker.DropAckAfter)) {
			return errors.New("existing owner witness stage marker has an invalid lost-ACK boundary")
		}
		stageReleaseState, knownStage := linuxV2NativeWitnessStageReleaseState(stage)
		if marker.NativeReleaseState == "" {
			marker.NativeReleaseState = linuxV2NativeWitnessNativeReleaseUnknown
			if knownStage {
				// Legacy marker position only describes state at that stage; the
				// final not_released assessment below requires the exact held boundary.
				marker.NativeReleaseState = stageReleaseState
			}
		}
		if !linuxV2NativeWitnessValidReleaseState(marker.NativeReleaseState) ||
			knownStage && marker.NativeReleaseState != stageReleaseState {
			return errors.New("existing owner witness stage marker has an inconsistent native-release state")
		}
		if marker.NativeReleaseState == linuxV2NativeWitnessNativeReleaseReleased {
			releaseStageObserved = true
		}
		if marker.Stage == witness.request.Barrier.HoldAfter && marker.HoldAfter == witness.request.Barrier.HoldAfter &&
			marker.NativeReleaseState == linuxV2NativeWitnessNativeReleaseNotReleased {
			heldPreReleaseStageObserved = true
		}
		if err := witness.setStage(stage); err != nil {
			return err
		}
		if marker.DetachedChild != nil {
			copy := *marker.DetachedChild
			witness.child = &copy
			witness.summary.DetachedChild = &copy
		}
		if marker.Target.PID > 0 && marker.Target.Identity != "" {
			witness.summary.Target = marker.Target
		}
		witness.summary.NativeReleaseState = marker.NativeReleaseState
		if marker.NativeReleaseState == linuxV2NativeWitnessNativeReleaseReleased && !witness.stages.NativeReleased {
			if err := witness.setStage(linuxV2NativeWitnessReleaseStage); err != nil {
				return err
			}
		}
	}
	if witness.request.Case == "stage_replay" {
		switch {
		case releaseStageObserved || journalReleaseState == linuxV2NativeWitnessNativeReleaseReleased:
			witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseReleased
		case heldPreReleaseStageObserved || journalReleaseState == linuxV2NativeWitnessNativeReleaseNotReleased:
			witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseNotReleased
		default:
			witness.summary.NativeReleaseState = linuxV2NativeWitnessNativeReleaseUnknown
		}
	}
	witness.refreshDetachedChildReaped()
	return nil
}

func (witness *linuxV2NativeWitnessRun) installRunnerBarrierEnvironment() error {
	linuxV2NativeWitnessRunnerEnvironment.Lock()
	keys := []string{
		"SYMMETRY_PRODUCTION_LINUX_CONTAINMENT_WITNESS",
		"SYMMETRY_RUNNER_COMMIT_RESUME_BARRIER_REACHED_FILE",
		"SYMMETRY_RUNNER_COMMIT_RESUME_BARRIER_RELEASE_FILE",
		"SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_REACHED_FILE",
		"SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_RELEASE_FILE",
		"SYMMETRY_LINUX_SUPERVISOR_STOP_RECEIPT_BARRIER_REACHED_FILE",
		"SYMMETRY_LINUX_SUPERVISOR_STOP_RECEIPT_BARRIER_RELEASE_FILE",
	}
	previous := make(map[string]struct {
		value string
		set   bool
	}, len(keys))
	for _, key := range keys {
		value, set := os.LookupEnv(key)
		previous[key] = struct {
			value string
			set   bool
		}{value: value, set: set}
		if err := os.Unsetenv(key); err != nil {
			for restoreKey, old := range previous {
				if old.set {
					_ = os.Setenv(restoreKey, old.value)
				} else {
					_ = os.Unsetenv(restoreKey)
				}
			}
			linuxV2NativeWitnessRunnerEnvironment.Unlock()
			return errors.New("clear inherited process-witness environment")
		}
	}
	witness.runnerBarrierRestore = func() {
		for key, old := range previous {
			if old.set {
				_ = os.Setenv(key, old.value)
			} else {
				_ = os.Unsetenv(key)
			}
		}
		linuxV2NativeWitnessRunnerEnvironment.Unlock()
	}
	if witness.request.Barrier.HoldAfter != linuxV2NativeWitnessLeaseStage {
		return nil
	}
	if witness.request.Barrier.TimeoutSeconds != linuxV2NativeOwnerWitnessTimeoutMax {
		witness.restoreRunnerBarrierEnvironment()
		return errors.New("Runner lease-armed barrier requires its fixed 30-second timeout")
	}
	reached := filepath.Join(witness.request.Barrier.Directory, ".runner-lease-armed")
	if _, err := os.Lstat(reached); !errors.Is(err, os.ErrNotExist) {
		witness.restoreRunnerBarrierEnvironment()
		return errors.New("Runner lease-armed reached marker already exists or cannot be inspected")
	}
	if err := os.Setenv("SYMMETRY_PRODUCTION_LINUX_CONTAINMENT_WITNESS", "1"); err != nil {
		witness.restoreRunnerBarrierEnvironment()
		return errors.New("enable bounded Runner lease witness barrier")
	}
	if err := os.Setenv("SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_REACHED_FILE", reached); err != nil {
		witness.restoreRunnerBarrierEnvironment()
		return errors.New("configure Runner lease witness reached marker")
	}
	if err := os.Setenv("SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_RELEASE_FILE", witness.request.Barrier.ReleaseFile); err != nil {
		witness.restoreRunnerBarrierEnvironment()
		return errors.New("configure Runner lease witness release marker")
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) restoreRunnerBarrierEnvironment() {
	if witness.runnerBarrierRestore == nil {
		return
	}
	restore := witness.runnerBarrierRestore
	witness.runnerBarrierRestore = nil
	restore()
}

func (witness *linuxV2NativeWitnessRun) watchRunnerLeaseBarrier(daemon *daemon, store journalStore) {
	reached := filepath.Join(witness.request.Barrier.Directory, ".runner-lease-armed")
	go func() {
		timer := time.NewTimer(time.Duration(witness.request.Barrier.TimeoutSeconds) * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(linuxV2NativeOwnerWitnessPoll)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(reached); err == nil {
				err = witness.stage(linuxV2NativeWitnessLeaseStage, daemon, store, false)
				witness.mu.Lock()
				witness.runnerBarrierErr = err
				witness.mu.Unlock()
				return
			} else if !errors.Is(err, os.ErrNotExist) {
				witness.mu.Lock()
				witness.runnerBarrierErr = errors.New("inspect Runner lease-armed witness marker")
				witness.mu.Unlock()
				return
			}
			select {
			case <-witness.ctx.Done():
				return
			case <-timer.C:
				witness.mu.Lock()
				witness.runnerBarrierErr = errors.New("Runner did not reach the initial lease-ack barrier before its bound")
				witness.mu.Unlock()
				return
			case <-ticker.C:
			}
		}
	}()
}

func (witness *linuxV2NativeWitnessRun) wrapLinuxV2Callbacks(
	daemon *daemon,
	store journalStore,
	callbacks *execution.LinuxV2JournalCallbacks,
) error {
	if callbacks == nil {
		return errors.New("owner witness Linux v2 callback set is unavailable")
	}
	stageAfter := func(stage string, already bool, callbackErr error) error {
		if callbackErr != nil {
			return callbackErr
		}
		if err := witness.stage(stage, daemon, store, true); err != nil {
			return err
		}
		return witness.dropAckAfterStage(stage, already)
	}
	reserve := callbacks.Reserve
	callbacks.Reserve = func(value state.LinuxCgroupReservation) error {
		return stageAfter(linuxV2NativeWitnessReserveStage, false, reserve(value))
	}
	markCreate := callbacks.MarkCreateStarted
	callbacks.MarkCreateStarted = func(value state.LinuxCgroupReservation) error {
		return stageAfter(linuxV2NativeWitnessCreateStage, false, markCreate(value))
	}
	bindLeaf := callbacks.BindLeaf
	callbacks.BindLeaf = func(value state.LinuxCgroupReservation, identity authority.LinuxCgroupIdentity) error {
		return stageAfter(linuxV2NativeWitnessLeafStage, false, bindLeaf(value, identity))
	}
	bindHelper := callbacks.BindHelper
	callbacks.BindHelper = func(value state.LinuxCgroupReservation, identity authority.LinuxCgroupProcessIdentity) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessHelperStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessHelperStage, already, bindHelper(value, identity))
	}
	bindLauncher := callbacks.BindLauncher
	callbacks.BindLauncher = func(value state.LinuxCgroupReservation, identity authority.LinuxCgroupProcessIdentity) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessLauncherStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessLauncherStage, already, bindLauncher(value, identity))
	}
	bindGate := callbacks.BindGate
	callbacks.BindGate = func(value state.LinuxCgroupReservation, identity authority.LinuxCgroupGateIdentity) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessGateStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessGateStage, already, bindGate(value, identity))
	}
	prepare := callbacks.PrepareHandoff
	callbacks.PrepareHandoff = func(value authority.SupervisorHandoff) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessPrepareStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessPrepareStage, already, prepare(value))
	}
	commit := callbacks.CommitHandoff
	callbacks.CommitHandoff = func(value authority.SupervisorHandoff, at time.Time) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessCommitStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessCommitStage, already, commit(value, at))
	}
	recordReceipt := callbacks.RecordStopReceipt
	callbacks.RecordStopReceipt = func(handoff authority.SupervisorHandoff, receipt authority.StopReceipt) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessStopReceiptStage)
		if err != nil {
			return err
		}
		return stageAfter(linuxV2NativeWitnessStopReceiptStage, already, recordReceipt(handoff, receipt))
	}
	clearHandoff := callbacks.ClearHandoffV2
	callbacks.ClearHandoffV2 = func(handoff authority.SupervisorHandoff, release platform.LinuxCgroupV2Release) error {
		proof, issued := release.Snapshot()
		if !issued || proof.Validate() != nil || proof.StopReceipt == nil || proof.CgroupIdentity == nil {
			return errors.New("witness leaf-removal barrier requires the exact opaque platform release")
		}
		witness.noteOpaqueRelease(proof.Version, proof.LeafDisposition)
		return witness.clearAfterLeafRemoval(daemon, store, func() error {
			return clearHandoff(handoff, release)
		})
	}
	clearProcess := callbacks.ClearProcessDetailsV2
	callbacks.ClearProcessDetailsV2 = func(pid int, identity string, release platform.LinuxCgroupV2Release) error {
		proof, issued := release.Snapshot()
		if !issued || proof.Validate() != nil || proof.StopReceipt == nil || proof.CgroupIdentity == nil ||
			proof.TargetPID != pid || proof.TargetIdentity != identity {
			return errors.New("witness leaf-removal barrier requires the exact opaque platform release for the target")
		}
		witness.noteOpaqueRelease(proof.Version, proof.LeafDisposition)
		return witness.clearAfterLeafRemoval(daemon, store, func() error {
			return clearProcess(pid, identity, release)
		})
	}
	clearReservation := callbacks.ClearReservationV2
	callbacks.ClearReservationV2 = func(reservation state.LinuxCgroupReservation, release platform.LinuxCgroupV2Release) error {
		proof, issued := release.SnapshotPreGate()
		if !issued || proof.Validate() != nil {
			return errors.New("witness pre-gate removal barrier requires the exact opaque platform release")
		}
		witness.noteOpaqueRelease(proof.Version, proof.LeafDisposition)
		return witness.clearAfterLeafRemoval(daemon, store, func() error {
			return clearReservation(reservation, release)
		})
	}
	callbacks.DropAckAfter = func(stage string, ownerEffectAlreadyAckedOnEntry bool) error {
		if stage != linuxV2NativeWitnessLeaseStage && stage != linuxV2NativeWitnessReleaseStage {
			return nil
		}
		selected := witness.request.DropAckAfter == stage
		runnerRelease := false
		ackLease := false
		switch stage {
		case linuxV2NativeWitnessReleaseStage:
			kind, err := harness.ParseKind(witness.request.Harness)
			if err != nil {
				return fmt.Errorf("derive the owner witness release seam from its request harness: %w", err)
			}
			runnerRelease = !linuxV2NativeWitnessStagesReleaseFromStartProcess(kind)
		default:
			witness.mu.Lock()
			// The ACK stages the lease unless the runner seam or a replay already owns it.
			ackLease = !witness.stages.InitialLeaseAcked &&
				witness.request.Barrier.HoldAfter != linuxV2NativeWitnessLeaseStage
			witness.mu.Unlock()
		}
		if (!selected && !runnerRelease && !ackLease) || ownerEffectAlreadyAckedOnEntry {
			return nil
		}
		if stage == linuxV2NativeWitnessReleaseStage {
			if err := witness.captureReleasedNativeTarget(store); err != nil {
				return err
			}
			if !runnerRelease {
				// The daemon.start seam already staged and held this exact marker.
				return witness.dropAckAfterStage(stage, ownerEffectAlreadyAckedOnEntry)
			}
		}
		if err := witness.stage(stage, daemon, store, true); err != nil {
			return err
		}
		return witness.dropAckAfterStage(stage, ownerEffectAlreadyAckedOnEntry)
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) clearAfterLeafRemoval(daemon *daemon, store journalStore, clear func() error) error {
	already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessClearedStage)
	if err != nil {
		return err
	}
	return runLinuxV2WitnessReleaseClearCallbacks(
		func() error { return witness.stage(linuxV2NativeWitnessLeafRemovedStage, daemon, store, true) },
		clear,
		func() error {
			if err := witness.markJournalClearedStage(daemon, store); err != nil {
				return err
			}
			return witness.dropAckAfterStage(linuxV2NativeWitnessClearedStage, already)
		},
	)
}

func (witness *linuxV2NativeWitnessRun) stageEffectAlreadyPresent(store journalStore, stage string) (bool, error) {
	if witness.request.DropAckAfter != stage {
		return false, nil
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return false, fmt.Errorf("read exact RunJournal before %s response-loss injection: %w", stage, err)
	}
	if !linuxV2JournalMatchesFence(journal, key, witness.request.Fence) {
		return false, errors.New("response-loss injection RunJournal differs from its exact RunKey/fence")
	}
	switch stage {
	case linuxV2NativeWitnessHelperStage:
		return journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Helper != nil, nil
	case linuxV2NativeWitnessLauncherStage:
		return journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Launcher != nil, nil
	case linuxV2NativeWitnessGateStage:
		return journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Gate != nil ||
			journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil, nil
	case linuxV2NativeWitnessPrepareStage:
		return journal.ContainmentHandoff != nil || journal.ContainmentAuthority != nil ||
			journal.ContainmentCgroupReleaseProof != nil, nil
	case linuxV2NativeWitnessCommitStage:
		return journal.ContainmentAuthority != nil || journal.ContainmentCgroupReleaseProof != nil, nil
	case linuxV2NativeWitnessCheckoutStage:
		return journal.LinuxCloneCheckoutReceipt != nil, nil
	case linuxV2NativeWitnessStopReceiptStage:
		return journal.ContainmentHandoff != nil && journal.ContainmentHandoff.StopReceipt != nil ||
			journal.ContainmentAuthority != nil && journal.ContainmentAuthority.StopReceipt != nil ||
			journal.ContainmentCgroupReleaseProof != nil && journal.ContainmentCgroupReleaseProof.StopReceipt != nil, nil
	case linuxV2NativeWitnessClearedStage:
		return !journal.HasProcessDetails() && journal.ContainmentCgroup == nil && journal.ContainmentHandoff == nil &&
			journal.ContainmentAuthority == nil && (journal.ContainmentCgroupReleaseProof != nil ||
			journal.ContainmentCgroupPreGateReleaseProof != nil), nil
	default:
		return false, nil
	}
}

func (witness *linuxV2NativeWitnessRun) dropAckAfterStage(stage string, already bool) error {
	if witness.request.DropAckAfter != stage || already {
		return nil
	}
	if !linuxV2NativeWitnessAckLossSupported(stage) {
		return errors.New("unsupported Linux v2 ACK-loss injection stage")
	}
	return execution.ErrLinuxV2MutationAckLost
}

func runLinuxV2WitnessReleaseClearCallbacks(stageLeafRemoved, clear, stageJournalCleared func() error) error {
	if err := stageLeafRemoved(); err != nil {
		return err
	}
	if err := clear(); err != nil {
		return err
	}
	return stageJournalCleared()
}

func (witness *linuxV2NativeWitnessRun) installCloneCallbacks(
	daemon *daemon,
	store journalStore,
	grant authority.LinuxCloneGrant,
	callbacks *execution.LinuxV2JournalCallbacks,
) error {
	if callbacks == nil || witness.cloneWorkspace == nil || grant.Validate() != nil ||
		grant.Intent.RunID != witness.request.RunKey.RunID || grant.Intent.Generation != witness.request.RunKey.Generation ||
		grant.Intent.ResourceID != witness.request.Subject.ResourceID || grant.Intent.BaseCommit != witness.request.Subject.Commit ||
		grant.Intent.BaseTreeDigest != witness.request.Subject.TreeDigest {
		return errors.New("owner witness clone callbacks differ from the exact RunKey/Subject grant")
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	fence := witness.request.Fence
	cloneCallbacks := daemon.linuxCloneJournalCallbacks(key, fence)
	callbacks.RecordLinuxCloneCheckoutReady = func(receipt authority.LinuxCloneCheckoutReceipt) error {
		already, err := witness.stageEffectAlreadyPresent(store, linuxV2NativeWitnessCheckoutStage)
		if err != nil {
			return err
		}
		if err := witness.cloneWorkspace.ValidateLinuxCloneCheckout(grant, receipt); err != nil {
			return fmt.Errorf("validate exact B-created witness checkout before READY: %w", err)
		}
		if err := cloneCallbacks.CheckoutReady(grant.Intent, receipt); err != nil {
			return err
		}
		journal, err := daemon.loadLinuxCloneRunJournal(key, fence, grant, &receipt)
		if err != nil || journal.LinuxCloneCheckoutReceipt == nil || !journal.LinuxCloneCheckoutReceipt.Equal(receipt) {
			return errors.Join(errors.New("owner witness checkout READY did not read back exactly"), err)
		}
		witness.mu.Lock()
		witness.summary.Clone.CheckoutReady = true
		witness.summary.Clone.CheckoutDevice = receipt.TargetDevice
		witness.summary.Clone.CheckoutInode = receipt.TargetInode
		witness.mu.Unlock()
		if err := witness.stage(linuxV2NativeWitnessCheckoutStage, daemon, store, true); err != nil {
			return err
		}
		return witness.dropAckAfterStage(linuxV2NativeWitnessCheckoutStage, already)
	}
	callbacks.LinuxCloneProposedCommit = func(context.Context, execution.LinuxCloneRunOutcome) (string, bool, error) {
		// This witness never classifies native output as Goal progress or a
		// candidate artifact; no A-owned source ref may be promoted here.
		return "", false, nil
	}
	callbacks.RetainUnpromotedLinuxClone = func(ctx context.Context) error {
		if ctx == nil {
			return errors.New("owner witness clone-retention context is nil")
		}
		journal, err := store.LoadJournal(key)
		if err != nil || !linuxV2JournalMatchesFence(journal, key, fence) || journal.LinuxCloneIntent == nil ||
			!journal.LinuxCloneIntent.Equal(grant.Intent) || journal.LinuxCloneSeedReceipt == nil ||
			!journal.LinuxCloneSeedReceipt.Equal(grant.Seed) || journal.LinuxClonePromotionIntent != nil ||
			journal.LinuxClonePromotionReceipt != nil ||
			!linuxCloneDurableStopReady(journal) {
			return errors.Join(errors.New("owner witness clone cannot be retained without exact durable stop evidence"), err)
		}
		return daemon.persistLinuxV2Mutation(store, key, fence, "retain isolated owner witness clone", func() (state.RunJournal, error) {
			return store.RetainWorkspace(key)
		}, func(current state.RunJournal) bool {
			return current.LinuxCloneIntent != nil && current.LinuxCloneIntent.Equal(grant.Intent) &&
				current.LinuxCloneSeedReceipt != nil && current.LinuxCloneSeedReceipt.Equal(grant.Seed) &&
				current.LinuxClonePromotionIntent == nil && current.LinuxClonePromotionReceipt == nil && current.RetainWorkspace
		})
	}
	callbacks.PromoteLinuxClone = func(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt, string, authority.StopReceipt, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error) {
		return authority.LinuxClonePromotionReceipt{}, errors.New("isolated owner witness never promotes native work")
	}
	callbacks.RecordLinuxClonePromotion = func(receipt authority.LinuxClonePromotionReceipt) error {
		return errors.New("isolated owner witness never records native promotion")
	}
	callbacks.FinalizeNoCheckoutLinuxCloneAfterRetirement = func(ctx context.Context, intent authority.LinuxCloneIntent, seed *authority.LinuxCloneSeedReceipt, preGate *authority.LinuxCgroupPreGateReleaseProof, abort *authority.LinuxCgroupReservationAbortProof) error {
		if !intent.Equal(grant.Intent) || seed != nil && !seed.Equal(grant.Seed) {
			return errors.New("owner witness no-checkout cleanup differs from its exact clone grant")
		}
		return daemon.abortLinuxV2CloneAfterRetirement(ctx, key, fence, intent, seed, preGate, abort)
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) markJournalClearedStage(daemon *daemon, store journalStore) error {
	journal, err := store.LoadJournal(state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation})
	if err != nil {
		return fmt.Errorf("read owner witness after exact v2 clear: %w", err)
	}
	if journal.HasProcessDetails() || journal.ContainmentCgroup != nil || journal.ContainmentAuthority != nil || journal.ContainmentHandoff != nil {
		return nil
	}
	return witness.stage(linuxV2NativeWitnessClearedStage, daemon, store, true)
}

func (witness *linuxV2NativeWitnessRun) noteOpaqueRelease(version int, disposition string) {
	witness.mu.Lock()
	witness.summary.Release = linuxV2NativeWitnessRelease{
		Version: version, LeafDisposition: disposition, OpaquePlatformRelease: true,
		LeafRemoved: disposition == authority.LinuxCgroupLeafRemoved ||
			disposition == authority.LinuxCgroupLeafAbsentAfterReceipt,
	}
	witness.mu.Unlock()
}
