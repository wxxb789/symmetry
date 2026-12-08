//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/windows"
)

func preparedSupervisorEndpoint(handoff authority.SupervisorHandoff) (containmentSupervisorEndpoint, error) {
	if err := handoff.Validate(); err != nil {
		return containmentSupervisorEndpoint{}, err
	}
	if handoff.SupervisorPID == 0 || handoff.SupervisorIdentity == "" {
		return containmentSupervisorEndpoint{}, errors.New("unbound supervisor handoff requires an explicit abort proof")
	}
	return containmentSupervisorEndpoint{
		LaunchToken:        handoff.LaunchToken,
		TargetPID:          handoff.TargetPID,
		TargetIdentity:     handoff.TargetIdentity,
		SupervisorPID:      handoff.SupervisorPID,
		SupervisorIdentity: handoff.SupervisorIdentity,
		PipeName:           containmentSupervisorPipePrefix + handoff.PipeToken,
		Token:              handoff.PipeToken,
		JobID:              handoff.JobID,
		JobName:            containmentJobName(handoff.JobID),
		Secret:             handoff.Secret,
	}, nil
}

// Never sends the secret and cannot authorize a bootstrap by itself. A missing pipe, PID, or Job
// is returned as an error rather than interpreted as an abort or a successful stop.
func DiscoverPreparedSupervisor(handoff authority.SupervisorHandoff) (authority.SupervisorHandoff, error) {
	endpoint, err := preparedSupervisorEndpoint(handoff)
	if err != nil {
		return authority.SupervisorHandoff{}, err
	}
	deadline := time.Now().Add(containmentSupervisorConnectionPoll)
	for {
		pipe, err := openContainmentSupervisorEndpointPipe(endpoint.PipeName)
		if err == nil {
			serverPID := uint32(0)
			if err := withContainmentSupervisorPipeHandle(pipe, func(handle windows.Handle) error {
				return getContainmentSupervisorServerPID(handle, &serverPID)
			}); err != nil {
				_ = pipe.Close()
				return authority.SupervisorHandoff{}, fmt.Errorf("read prepared supervisor pipe owner: %w", err)
			}
			serverIdentity, err := readSupervisorProcessIdentity(int(serverPID))
			_ = pipe.Close()
			if err != nil {
				return authority.SupervisorHandoff{}, fmt.Errorf("read prepared supervisor identity: %w", err)
			}
			if endpoint.SupervisorPID != 0 && endpoint.SupervisorPID != int(serverPID) {
				return authority.SupervisorHandoff{}, errors.New("prepared supervisor PID mismatch")
			}
			if endpoint.SupervisorIdentity != "" && endpoint.SupervisorIdentity != serverIdentity {
				return authority.SupervisorHandoff{}, errors.New("prepared supervisor creation identity mismatch")
			}
			bound := handoff.Clone()
			bound.SupervisorPID = int(serverPID)
			bound.SupervisorIdentity = serverIdentity
			if err := bound.Validate(); err != nil {
				return authority.SupervisorHandoff{}, err
			}
			return bound, nil
		}
		if !retryableSupervisorPipeError(err) || time.Now().After(deadline) {
			return authority.SupervisorHandoff{}, fmt.Errorf("discover prepared supervisor pipe: %w", err)
		}
		time.Sleep(containmentSupervisorProbeInterval)
	}
}

// When the handoff has no helper identity, Bind is invoked after the same-connection server
// identity check and before the secret-bearing bootstrap is written.
func BootstrapPreparedSupervisor(handoff authority.SupervisorHandoff, bind func(authority.SupervisorHandoff, int, string) error) (authority.SupervisorHandoff, error) {
	endpoint, err := preparedSupervisorEndpoint(handoff)
	if err != nil {
		return authority.SupervisorHandoff{}, err
	}
	bound := handoff.Clone()
	if err := bootstrapContainmentSupervisor(context.Background(), endpoint, handoff, nil); err != nil {
		if handoff.SupervisorPID != 0 && errors.Is(err, errContainmentSupervisorOwnerLost) {
			return handoff.Clone(), &SupervisorOwnerLostError{
				Stage: SupervisorHandoffStagePostAuth,
				Err:   err,
			}
		}
		return authority.SupervisorHandoff{}, err
	}
	if err := bound.Validate(); err != nil {
		return authority.SupervisorHandoff{}, err
	}
	return bound, nil
}

// The helper refuses abort after owner EOF; callers must use Recover and retain the durable
// stop receipt in that case.
func AbortPreparedSupervisor(handoff authority.SupervisorHandoff) (authority.StopReceipt, error) {
	return stopPreparedSupervisor(handoff, "abort")
}

// RecoverPreparedSupervisor obtains the exact replayable empty-Job witness
// after owner loss or an uncertain commit boundary.
func RecoverPreparedSupervisor(handoff authority.SupervisorHandoff) (authority.StopReceipt, error) {
	if handoff.StopReceipt != nil && handoff.StopReceipt.ValidForHandoff(handoff) {
		return *handoff.StopReceipt, nil
	}
	return stopPreparedSupervisor(handoff, "recover")
}

func stopPreparedSupervisor(handoff authority.SupervisorHandoff, operation string) (authority.StopReceipt, error) {
	if err := handoff.Validate(); err != nil {
		return authority.StopReceipt{}, err
	}
	endpoint, err := containmentEndpointForHandoff(handoff)
	if err != nil {
		return authority.StopReceipt{}, err
	}
	response, err := requestContainmentSupervisor(endpoint, operation, time.Now().Add(containmentSupervisorConnect))
	if err != nil {
		return authority.StopReceipt{}, fmt.Errorf("%s prepared supervisor: %w", operation, err)
	}
	if err := validateSupervisorResponse(endpoint, operation, response); err != nil {
		return authority.StopReceipt{}, err
	}
	if (operation == "abort" && response.Status != "aborted") || (operation == "recover" && response.Status != "stopped") || response.ActiveProcesses != 0 {
		return authority.StopReceipt{}, fmt.Errorf("prepared supervisor %s did not prove an empty Job", operation)
	}
	return supervisorStopReceiptFromResponse(response, "stopped"), nil
}

// ReleasePreparedSupervisor releases the helper only after the exact stop
// receipt has been durably recorded by the caller.
func ReleasePreparedSupervisor(handoff authority.SupervisorHandoff) (authority.SupervisorHandoffReleaseProof, error) {
	if err := handoff.Validate(); err != nil {
		return authority.SupervisorHandoffReleaseProof{}, err
	}
	if handoff.StopReceipt == nil || !handoff.StopReceipt.ValidForHandoff(handoff) {
		return authority.SupervisorHandoffReleaseProof{}, errContainmentSupervisorStopReceiptUnavailable
	}
	return releasePreparedSupervisor(handoff)
}

// Explicit pre-authority counterpart to ReleasePreparedSupervisor, intentionally separate so a
// caller cannot release an uncertain/committed handoff without a durable stop receipt.
func ReleaseAbortedSupervisor(handoff authority.SupervisorHandoff) (authority.SupervisorHandoffReleaseProof, error) {
	if err := handoff.Validate(); err != nil {
		return authority.SupervisorHandoffReleaseProof{}, err
	}
	return releasePreparedSupervisor(handoff)
}

func releasePreparedSupervisor(handoff authority.SupervisorHandoff) (authority.SupervisorHandoffReleaseProof, error) {
	endpoint, err := containmentEndpointForHandoff(handoff)
	if err != nil {
		return authority.SupervisorHandoffReleaseProof{}, err
	}
	response, err := requestContainmentSupervisor(endpoint, "release", time.Now().Add(containmentSupervisorConnect))
	if err != nil {
		if handoff.StopReceipt != nil && handoff.StopReceipt.ValidForHandoff(handoff) {
			if proof, replayErr := releaseProofAfterLostResponse(endpoint, handoff); replayErr == nil {
				return proof, nil
			} else {
				return authority.SupervisorHandoffReleaseProof{}, errors.Join(
					fmt.Errorf("release prepared supervisor: %w", err),
					replayErr,
				)
			}
		}
		return authority.SupervisorHandoffReleaseProof{}, fmt.Errorf("release prepared supervisor: %w", err)
	}
	if err := validateSupervisorResponse(endpoint, "release", response); err != nil {
		return authority.SupervisorHandoffReleaseProof{}, err
	}
	if response.Status != "released" || response.ActiveProcesses != 0 {
		return authority.SupervisorHandoffReleaseProof{}, errors.New("prepared supervisor release was not acknowledged")
	}
	return handoff.ReleaseProof(), nil
}

func releaseProofAfterLostResponse(endpoint containmentSupervisorEndpoint, handoff authority.SupervisorHandoff) (authority.SupervisorHandoffReleaseProof, error) {
	if err := proveSupervisorExitedOrAbsent(endpoint.SupervisorPID, endpoint.SupervisorIdentity); err != nil {
		return authority.SupervisorHandoffReleaseProof{}, fmt.Errorf("prove prepared supervisor exit after lost release response: %w", err)
	}
	return handoff.ReleaseProof(), nil
}

// A matching identity with WAIT_TIMEOUT is deliberately unresolved: a missing pipe is not proof
// that a live helper released its authority.
func proveSupervisorExitedOrAbsent(pid int, expectedIdentity string) error {
	handle, err := openSupervisorObservationProcess(pid)
	if err != nil {
		if supervisorProcessMissing(err) {
			return nil
		}
		return fmt.Errorf("open helper observation process: %w", err)
	}
	defer func() { _ = closeSupervisorObservationProcess(handle) }()

	actualIdentity, err := readSupervisorObservationIdentity(pid, handle)
	if err != nil {
		return fmt.Errorf("read helper observation identity: %w", err)
	}
	if actualIdentity != expectedIdentity {
		return nil
	}

	waitResult, err := waitSupervisorObservationProcess(handle)
	if err != nil {
		return fmt.Errorf("wait for helper observation: %w", err)
	}
	switch waitResult {
	case waitObject0:
		return nil
	case waitTimeout:
		return errors.New("helper with exact identity is still live")
	default:
		return fmt.Errorf("wait for helper observation returned %#x", waitResult)
	}
}

func supervisorProcessMissing(err error) bool {
	return errors.Is(err, syscall.Errno(2)) || errors.Is(err, syscall.Errno(87)) || errors.Is(err, os.ErrNotExist)
}

func supervisorPipeMissing(err error) bool {
	return errors.Is(err, syscall.Errno(2)) || errors.Is(err, os.ErrNotExist)
}

func processIdentityIsRunning(pid int) (bool, error) {
	handle, err := openProcessForIdentity(pid, 0)
	if err != nil {
		return false, err
	}
	defer syscall.CloseHandle(handle)
	var exitCode uint32
	if err := windows.GetExitCodeProcess(windows.Handle(handle), &exitCode); err != nil {
		return false, err
	}
	return exitCode == 259, nil // STILL_ACTIVE
}

// Requires caller-owned old-writer quiescence, an exact creator/recovery Windows session, and
// exact absence of Job/target/helper; PID reuse, a recreated Job, or an access error fails closed.
func ProvePreparedSupervisorAborted(handoff authority.SupervisorHandoff, verifyOldOwnerQuiesced SupervisorHandoffAbortVerifier) (authority.SupervisorHandoffAbortProof, error) {
	if err := validateWindowsSupervisorAbortPreconditions(handoff, verifyOldOwnerQuiesced); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if err := verifyOldOwnerQuiesced(); err != nil {
		return authority.SupervisorHandoffAbortProof{}, fmt.Errorf("verify old supervisor owner quiescence: %w", err)
	}
	if err := proveContainmentJobAbsent(handoff.JobID); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if err := proveExactProcessAbsent(handoff.TargetPID, handoff.TargetIdentity, "target"); err != nil {
		return authority.SupervisorHandoffAbortProof{}, err
	}
	if handoff.SupervisorPID > 0 {
		if err := proveExactProcessAbsent(handoff.SupervisorPID, handoff.SupervisorIdentity, "supervisor"); err != nil {
			return authority.SupervisorHandoffAbortProof{}, err
		}
	}
	proof := authority.SupervisorHandoffAbortProof{
		Version:            authority.SupervisorHandoffAbortProofVersion,
		Disposition:        authority.SupervisorHandoffAbortDisposition,
		LaunchToken:        handoff.LaunchToken,
		JobID:              handoff.JobID,
		CreatorSessionID:   cloneContainmentSessionID(handoff.CreatorSessionID),
		TargetPID:          handoff.TargetPID,
		TargetIdentity:     handoff.TargetIdentity,
		SupervisorPID:      handoff.SupervisorPID,
		SupervisorIdentity: handoff.SupervisorIdentity,
	}
	if err := proof.Validate(); err != nil || !proof.ValidFor(handoff) {
		if err != nil {
			return authority.SupervisorHandoffAbortProof{}, err
		}
		return authority.SupervisorHandoffAbortProof{}, errors.New("supervisor handoff abort proof does not match handoff")
	}
	return proof, nil
}

func validateWindowsSupervisorAbortPreconditions(handoff authority.SupervisorHandoff, verifyOldOwnerQuiesced SupervisorHandoffAbortVerifier) error {
	if verifyOldOwnerQuiesced == nil {
		return errors.New("supervisor handoff abort verifier is required")
	}
	if err := handoff.Validate(); err != nil {
		return err
	}
	if handoff.StopReceipt != nil {
		return errors.New("supervisor handoff abort cannot carry a stop receipt")
	}
	if handoff.CreatorSessionID == nil {
		return errors.New("supervisor handoff creator session is unavailable")
	}
	recoverySessionID, err := getCurrentContainmentSessionID()
	if err != nil {
		return fmt.Errorf("capture supervisor handoff recovery session: %w", err)
	}
	if recoverySessionID != *handoff.CreatorSessionID {
		return fmt.Errorf("supervisor handoff creator session %d does not match recovery session %d", *handoff.CreatorSessionID, recoverySessionID)
	}
	targetPID, _, err := parseWindowsProcessIdentity(handoff.TargetIdentity)
	if err != nil || targetPID != handoff.TargetPID {
		return errors.New("supervisor handoff target identity does not match PID")
	}
	return nil
}

func proveContainmentJobAbsent(jobID string) error {
	if !validContainmentToken(jobID) {
		return errors.New("supervisor handoff abort Job identifier is invalid")
	}
	handle, err := openNamedContainmentJob(containmentJobName(jobID))
	if err == nil {
		_ = closeJob(handle)
		return errors.New("supervisor handoff abort named Job still exists")
	}
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, syscall.Errno(2)) {
		return nil
	}
	return fmt.Errorf("supervisor handoff abort named Job absence is unproven: %w", err)
}

func proveExactProcessAbsent(pid int, expectedIdentity, label string) error {
	actualIdentity, err := readSupervisorProcessIdentity(pid)
	if err != nil {
		if supervisorProcessMissing(err) {
			return nil
		}
		return fmt.Errorf("supervisor handoff abort %s process absence is unproven: %w", label, err)
	}
	if actualIdentity != expectedIdentity {
		return fmt.Errorf("supervisor handoff abort %s process identity mismatch", label)
	}
	running, runningErr := processIdentityRunning(pid)
	if runningErr != nil {
		if supervisorProcessMissing(runningErr) {
			return nil
		}
		return fmt.Errorf("supervisor handoff abort %s process liveness is unproven: %w", label, runningErr)
	}
	if running {
		return fmt.Errorf("supervisor handoff abort %s process still exists", label)
	}
	return nil
}

// A plain process marker has no supervisor authority and therefore cannot prove a Windows Job
// stop after a daemon restart.
func RecoverPersistedContainment(pid int, value string) error {
	return fmt.Errorf("%w: persisted supervisor authority is unavailable", errContainmentStopUnproven)
}

func validatePersistedContainmentAuthority(persisted *authority.Supervisor) error {
	if persisted == nil {
		return fmt.Errorf("%w: persisted supervisor authority is unavailable", errContainmentStopUnproven)
	}
	if err := persisted.Validate(); err != nil {
		return fmt.Errorf("%w: invalid persisted supervisor authority", errContainmentStopUnproven)
	}
	return nil
}

func validatePersistedTargetIdentity(pid int, value string, persisted *authority.Supervisor) error {
	targetPID, _, err := parseWindowsProcessIdentity(value)
	if err != nil || pid <= 0 || targetPID != pid || persisted.TargetPID != pid || persisted.TargetIdentity != value {
		return fmt.Errorf("%w: persisted target identity does not match authority", errContainmentStopUnproven)
	}
	return nil
}

// Verifies the persisted helper PID/creation identity and pipe owner before sending the
// secret-bearing request; a missing or mismatched authority is always unknown stop.
func RecoverPersistedContainmentWithAuthority(pid int, value string, persisted *authority.Supervisor) (authority.StopReceipt, error) {
	if err := validatePersistedContainmentAuthority(persisted); err != nil {
		return authority.StopReceipt{}, err
	}
	if err := validatePersistedTargetIdentity(pid, value, persisted); err != nil {
		return authority.StopReceipt{}, err
	}
	if persisted.StopReceipt != nil && persisted.StopReceipt.ValidFor(*persisted) {
		return *persisted.StopReceipt, nil
	}
	endpoint, err := containmentEndpointForAuthority(*persisted)
	if err != nil {
		return authority.StopReceipt{}, fmt.Errorf("%w: persisted containment authority is invalid", errContainmentStopUnproven)
	}
	deadline := time.Now().Add(containmentSupervisorConnect)
	response, err := requestContainmentSupervisor(endpoint, "recover", deadline)
	if err != nil {
		return authority.StopReceipt{}, fmt.Errorf("%w: recover through containment supervisor: %v", errContainmentStopUnproven, err)
	}
	if err := validateSupervisorResponse(endpoint, "recover", response); err != nil {
		return authority.StopReceipt{}, fmt.Errorf("%w: invalid containment supervisor recovery proof: %v", errContainmentStopUnproven, err)
	}
	if response.Status != "stopped" || response.ActiveProcesses != 0 {
		return authority.StopReceipt{}, fmt.Errorf("%w: supervisor did not prove an empty Job", errContainmentStopUnproven)
	}
	return supervisorStopReceiptFromResponse(response, response.Status), nil
}

// The helper refuses release until its own stop state contains the same empty-Job proof, and a
// lost acknowledgement needs an exact helper exit/absence observation before clearing authority.
func ReleasePersistedContainmentWithAuthority(pid int, value string, persisted *authority.Supervisor) error {
	if err := validatePersistedContainmentAuthority(persisted); err != nil {
		return err
	}
	if persisted.StopReceipt == nil || !persisted.StopReceipt.ValidFor(*persisted) {
		return fmt.Errorf("%w: durable stop receipt is required before helper release", errContainmentStopUnproven)
	}
	if err := validatePersistedTargetIdentity(pid, value, persisted); err != nil {
		return err
	}
	endpoint, err := containmentEndpointForAuthority(*persisted)
	if err != nil {
		return fmt.Errorf("%w: persisted containment authority is invalid", errContainmentStopUnproven)
	}
	actualIdentity, identityErr := readSupervisorProcessIdentity(endpoint.SupervisorPID)
	if identityErr != nil {
		// A durable stop receipt makes a missing helper harmless only after the exact helper identity is
		// independently observed absent; never turn one failed identity read into release proof.
		if supervisorProcessMissing(identityErr) {
			if observationErr := proveSupervisorExitedOrAbsent(endpoint.SupervisorPID, endpoint.SupervisorIdentity); observationErr == nil {
				return nil
			} else {
				return fmt.Errorf("%w: prove helper exit after missing release identity: %v", errContainmentStopUnproven, observationErr)
			}
		}
		return fmt.Errorf("%w: read persisted supervisor identity: %v", errContainmentStopUnproven, identityErr)
	}
	if actualIdentity != endpoint.SupervisorIdentity {
		return fmt.Errorf("%w: persisted supervisor identity mismatch", errContainmentStopUnproven)
	}
	deadline := time.Now().Add(containmentSupervisorConnect)
	response, err := requestContainmentSupervisor(endpoint, "release", deadline)
	if err != nil {
		// A missing helper pipe is an idempotent release replay only after the exact helper process is
		// independently proven exited or absent; a live helper or PID reuse stays unresolved.
		if supervisorPipeMissing(err) {
			if observationErr := proveSupervisorExitedOrAbsent(endpoint.SupervisorPID, endpoint.SupervisorIdentity); observationErr == nil {
				return nil
			} else {
				return fmt.Errorf("%w: prove helper exit after missing release pipe: %v", errContainmentStopUnproven, observationErr)
			}
		}
		return fmt.Errorf("%w: release through containment supervisor: %v", errContainmentStopUnproven, err)
	}
	if err := validateSupervisorResponse(endpoint, "release", response); err != nil {
		return fmt.Errorf("%w: invalid containment supervisor release acknowledgement: %v", errContainmentStopUnproven, err)
	}
	if response.Status != "released" || response.ActiveProcesses != 0 {
		return fmt.Errorf("%w: supervisor did not acknowledge helper release", errContainmentStopUnproven)
	}
	return nil
}
