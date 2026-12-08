//go:build linux

package platform

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
)

// Tolerates only the short interval in which a killed process group is still visible to getpriority;
// identity, namespace, permission, and all other proof failures remain fail-closed.
func proveLinuxSupervisorGroupAbsentWithRetry(ctx context.Context, pid int, identity string, deadline time.Time) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil proof context", ErrPersistedProcessGroupUnproven)
	}
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	proofCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		if budgetErr := checkProcessGroupProbeBudget(proofCtx, deadline); budgetErr != nil {
			return fmt.Errorf("%w: %w", ErrPersistedProcessGroupUnproven, budgetErr)
		}
		err := linuxSupervisorProveProcessGroupAbsent(proofCtx, pid, identity)
		if budgetErr := checkProcessGroupProbeBudget(proofCtx, deadline); budgetErr != nil {
			if err == nil {
				return fmt.Errorf("%w: proof completed after deadline: %w", ErrPersistedProcessGroupUnproven, budgetErr)
			}
			return errors.Join(err, budgetErr)
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, errPersistedProcessGroupPresent) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		if remaining > containmentCloseProbeInterval {
			remaining = containmentCloseProbeInterval
		}
		timer := time.NewTimer(remaining)
		select {
		case <-proofCtx.Done():
			timer.Stop()
			return errors.Join(err, proofCtx.Err())
		case <-timer.C:
		}
	}
}

// Endpoint absence, helper identity mismatch, and unknown responses are all unresolved outcomes.
func StopPersistedLinuxSupervisor(value authority.Supervisor) (authority.StopReceipt, error) {
	receipt, _, _, err := stopPersistedLinuxSupervisor(value)
	return receipt, err
}

func StopPersistedLinuxSupervisorWithScanSeal(value authority.Supervisor) (authority.StopReceipt, uint64, error) {
	receipt, sequence, _, err := stopPersistedLinuxSupervisor(value)
	return receipt, sequence, err
}

func stopPersistedLinuxSupervisor(value authority.Supervisor) (authority.StopReceipt, uint64, linuxSupervisorStopReceiptSource, error) {
	if err := value.Validate(); err != nil {
		return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown, fmt.Errorf("validate persisted Linux supervisor authority: %w", err)
	}
	connection, err := dialLinuxSupervisorRecovery(value)
	if err != nil {
		if !isLinuxSupervisorRecoveryEndpointUnreachable(err) {
			return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown, fmt.Errorf("connect persisted Linux supervisor: %w", err)
		}
		if value.StopReceipt == nil || !value.StopReceipt.ValidFor(value) {
			return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown,
				fmt.Errorf("%w: absent helper endpoint cannot mint a stop receipt", ErrLinuxSupervisorStopUnproven)
		}
		if proofErr := provePersistedLinuxSupervisorStop(value); proofErr != nil {
			return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown, errors.Join(fmt.Errorf("connect persisted Linux supervisor: %w", err), proofErr)
		}
		return *value.StopReceipt, 0, linuxSupervisorStopReceiptFromAbsenceProof, nil
	}
	defer connection.Close()
	request := linuxSupervisorRequest{Version: linuxSupervisorProtocolVersion, Operation: linuxSupervisorOpStop, LaunchToken: value.LaunchToken, TargetPID: value.TargetPID, TargetIdentity: value.TargetIdentity, OwnerKind: value.OwnerKind, OwnerContext: value.OwnerContext, SupervisorPID: value.SupervisorPID, SupervisorIdentity: value.SupervisorIdentity, Token: value.PipeToken, JobID: value.JobID, Secret: value.Secret}
	response, err := exchangeLinuxSupervisorRecovery(connection, request, value)
	if err != nil {
		return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown, err
	}
	if response.Status != "stopped" || response.ActiveProcesses != 0 {
		return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown, fmt.Errorf("%w: persisted helper returned %q", ErrLinuxSupervisorStopUnproven, response.Status)
	}
	if response.ScanSealSequence == 0 {
		return authority.StopReceipt{}, 0, linuxSupervisorStopReceiptUnknown,
			fmt.Errorf("%w: persisted helper returned no terminal scan seal", ErrLinuxSupervisorStopUnproven)
	}
	receipt, receiptErr := persistedLinuxSupervisorStopReceipt(value)
	return receipt, response.ScanSealSequence, linuxSupervisorStopReceiptFromHelper, receiptErr
}

// Releases a helper after the caller has durably recorded the exact stop receipt.
func ReleasePersistedLinuxSupervisor(value authority.Supervisor) error {
	if err := value.Validate(); err != nil {
		return err
	}
	if value.StopReceipt == nil || !value.StopReceipt.ValidFor(value) {
		return ErrLinuxSupervisorStopUnproven
	}
	connection, err := dialLinuxSupervisorRecovery(value)
	if err != nil {
		if !isLinuxSupervisorRecoveryEndpointUnreachable(err) {
			return fmt.Errorf("connect persisted Linux supervisor for release: %w", err)
		}
		if proofErr := provePersistedLinuxSupervisorRelease(value); proofErr == nil {
			return nil
		} else {
			return errors.Join(fmt.Errorf("connect persisted Linux supervisor for release: %w", err), proofErr)
		}
	}
	defer connection.Close()
	request := linuxSupervisorRequest{Version: linuxSupervisorProtocolVersion, Operation: linuxSupervisorOpRelease, LaunchToken: value.LaunchToken, TargetPID: value.TargetPID, TargetIdentity: value.TargetIdentity, OwnerKind: value.OwnerKind, OwnerContext: value.OwnerContext, SupervisorPID: value.SupervisorPID, SupervisorIdentity: value.SupervisorIdentity, Token: value.PipeToken, JobID: value.JobID, Secret: value.Secret}
	response, err := exchangeLinuxSupervisorRecovery(connection, request, value)
	if err != nil {
		return err
	}
	if response.Status != "released" {
		return fmt.Errorf("release persisted Linux supervisor returned %q", response.Status)
	}
	return nil
}

func isLinuxSupervisorRecoveryEndpointUnreachable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

// An absent endpoint is not sufficient by itself: the exact helper, target identity, and
// original process group must all be absent as well.
func provePersistedLinuxSupervisorStop(value authority.Supervisor) error {
	if err := proveLinuxSupervisorProcessAbsent("helper", value.SupervisorPID, value.SupervisorIdentity); err != nil {
		return err
	}
	if err := proveLinuxSupervisorTargetAbsent(value.TargetPID, value.TargetIdentity); err != nil {
		return err
	}
	deadline := containmentDeadline(context.Background())
	if err := proveLinuxSupervisorGroupAbsentWithRetry(context.Background(), value.TargetPID, value.TargetIdentity, deadline); err != nil {
		return fmt.Errorf("prove persisted Linux supervisor process group absent: %w", err)
	}
	return nil
}

// The endpoint is cleared only after the exact stop receipt has been reconstructed and durably
// supplied by the caller.
func provePersistedLinuxSupervisorRelease(value authority.Supervisor) error {
	if err := provePersistedLinuxSupervisorStop(value); err != nil {
		return err
	}
	return retireLinuxSupervisorEndpoint(value.OwnerContext)
}

func proveLinuxSupervisorProcessAbsent(role string, pid int, expectedIdentity string) error {
	actualIdentity, err := linuxSupervisorProcessIdentity(pid)
	if err == nil {
		if actualIdentity == expectedIdentity {
			return fmt.Errorf("Linux supervisor %s is still present", role)
		}
		return fmt.Errorf("Linux supervisor %s PID %d has a different live identity %q", role, pid, actualIdentity)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("prove Linux supervisor %s absent: %w", role, err)
}

// retireLinuxSupervisorEndpoint removes only a stale socket that no longer
// accepts connections. A live or replacement listener remains unresolved.
func retireLinuxSupervisorEndpoint(ownerContext string) error {
	endpoint, err := linuxSupervisorEndpoint(ownerContext)
	if err != nil {
		return fmt.Errorf("parse Linux supervisor recovery endpoint: %w", err)
	}
	info, err := linuxSupervisorLstat(endpoint)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect Linux supervisor recovery endpoint: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("Linux supervisor recovery endpoint is not a socket")
	}
	connection, dialErr := net.DialTimeout("unix", endpoint, linuxSupervisorTimeout)
	if dialErr == nil {
		_ = connection.Close()
		return errors.New("Linux supervisor recovery endpoint still accepts connections")
	}
	dialErr = sanitizeLinuxSupervisorEndpointError(dialErr)
	if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) {
		return fmt.Errorf("probe stale Linux supervisor recovery endpoint: %w", dialErr)
	}
	if err := os.Remove(endpoint); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale Linux supervisor recovery endpoint: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	if _, err := linuxSupervisorLstat(endpoint); err == nil {
		return errors.New("Linux supervisor recovery endpoint remained after stale removal")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("verify stale Linux supervisor recovery endpoint removal: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	return nil
}

func requestLinuxSupervisorAbort(handoff authority.SupervisorHandoff) (bool, error) {
	endpoint, err := linuxSupervisorEndpoint(handoff.OwnerContext)
	if err != nil {
		return false, fmt.Errorf("connect Linux supervisor recovery endpoint: %w", err)
	}
	connection, err := net.DialTimeout("unix", endpoint, linuxSupervisorTimeout)
	if err != nil {
		err = sanitizeLinuxSupervisorEndpointError(err)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("connect Linux supervisor recovery endpoint: %w", err)
	}
	unixConnection, ok := connection.(*net.UnixConn)
	if !ok {
		_ = connection.Close()
		return false, errors.New("Linux supervisor abort connection is not Unix")
	}
	defer unixConnection.Close()
	if err := unixConnection.SetDeadline(time.Now().Add(linuxSupervisorTimeout)); err != nil {
		return true, fmt.Errorf("set Linux supervisor abort deadline: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	defer unixConnection.SetDeadline(time.Time{})
	expectedPID := handoff.SupervisorPID
	expectedIdentity := handoff.SupervisorIdentity
	if expectedPID > 0 {
		if err := verifyLinuxSupervisorPeerBeforeSecret(unixConnection, expectedPID, expectedIdentity); err != nil {
			return true, err
		}
	} else {
		if err := verifyLinuxSupervisorUnboundPeer(unixConnection, handoff.OwnerContext); err != nil {
			return true, err
		}
		credentials, err := linuxSupervisorPeerCredentials(unixConnection)
		if err != nil {
			return true, sanitizeLinuxSupervisorEndpointError(err)
		}
		expectedPID = int(credentials.Pid)
		expectedIdentity, err = linuxSupervisorHelperIdentity(handoff.OwnerContext)
		if err != nil {
			return true, err
		}
	}
	request := linuxSupervisorRequest{Version: linuxSupervisorProtocolVersion, Operation: linuxSupervisorOpAbort, LaunchToken: handoff.LaunchToken, TargetPID: handoff.TargetPID, TargetIdentity: handoff.TargetIdentity, OwnerKind: handoff.OwnerKind, OwnerContext: handoff.OwnerContext, SupervisorPID: handoff.SupervisorPID, SupervisorIdentity: handoff.SupervisorIdentity, Token: handoff.PipeToken, JobID: handoff.JobID, Secret: handoff.Secret}
	if err := writeLinuxSupervisorFrame(unixConnection, request); err != nil {
		return true, fmt.Errorf("send Linux supervisor abort request: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	var response linuxSupervisorResponse
	if err := readLinuxSupervisorFrame(bufio.NewReader(unixConnection), &response); err != nil {
		return true, fmt.Errorf("read Linux supervisor abort response: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	if response.Version != linuxSupervisorProtocolVersion || response.Operation != linuxSupervisorOpAbort || response.Sequence != request.Sequence || response.LaunchToken != handoff.LaunchToken || response.TargetPID != handoff.TargetPID || response.TargetIdentity != handoff.TargetIdentity || response.OwnerKind != handoff.OwnerKind || response.OwnerContext != handoff.OwnerContext || response.SupervisorPID != expectedPID || response.SupervisorIdentity != expectedIdentity || response.Token != handoff.PipeToken || response.JobID != handoff.JobID {
		return true, errors.New("Linux supervisor abort response identity mismatch")
	}
	if response.Status == "error" {
		if response.Error == "" {
			return true, errors.New("Linux supervisor abort returned an unspecified error")
		}
		return true, errors.New(response.Error)
	}
	if response.Status != "aborted" || response.ActiveProcesses != 0 {
		return true, fmt.Errorf("Linux supervisor abort returned %q with %d active processes", response.Status, response.ActiveProcesses)
	}
	if err := verifyLinuxSupervisorPeer(unixConnection, expectedPID, expectedIdentity); err != nil {
		return true, err
	}
	actualIdentity, err := linuxSupervisorProcessIdentity(response.SupervisorPID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, fmt.Errorf("Linux supervisor abort helper identity is not exact: %v", err)
	}
	if err == nil && actualIdentity != response.SupervisorIdentity {
		return true, fmt.Errorf("Linux supervisor abort helper identity is not exact: got %q, want %q", actualIdentity, response.SupervisorIdentity)
	}
	return true, nil
}

func waitForLinuxSupervisorAbortAbsence(handoff authority.SupervisorHandoff) error {
	deadline := time.Now().Add(linuxSupervisorTimeout)
	var lastErr error
	for {
		endpointErr := proveLinuxSupervisorEndpointAbsent(handoff.OwnerContext)
		var helperErr error
		if handoff.SupervisorPID > 0 {
			helperErr = proveLinuxSupervisorProcessAbsent("helper", handoff.SupervisorPID, handoff.SupervisorIdentity)
		}
		targetErr := proveLinuxSupervisorTargetAbsent(handoff.TargetPID, handoff.TargetIdentity)
		groupErr := linuxSupervisorProveProcessGroupAbsent(context.Background(), handoff.TargetPID, handoff.TargetIdentity)
		if endpointErr == nil && helperErr == nil && targetErr == nil && groupErr == nil {
			return nil
		}
		var causes []error
		if endpointErr != nil {
			causes = append(causes, endpointErr)
		}
		if helperErr != nil {
			causes = append(causes, helperErr)
		}
		if targetErr != nil {
			causes = append(causes, targetErr)
		}
		if groupErr != nil {
			causes = append(causes, fmt.Errorf("prove Linux supervisor process group absent: %w", groupErr))
		}
		lastErr = errors.Join(causes...)
		if !sleepUntilContainmentProbe(deadline) {
			return fmt.Errorf("Linux supervisor abort absence remained unproven: %w", lastErr)
		}
	}
}

func proveLinuxSupervisorEndpointAbsent(ownerContext string) error {
	endpoint, err := linuxSupervisorEndpoint(ownerContext)
	if err != nil {
		return fmt.Errorf("prove Linux supervisor recovery endpoint absent: %w", err)
	}
	if _, err := linuxSupervisorLstat(endpoint); err == nil {
		return errors.New("Linux supervisor recovery endpoint is still present")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("prove Linux supervisor recovery endpoint absent: %w", sanitizeLinuxSupervisorEndpointError(err))
	}
	return nil
}

func proveLinuxSupervisorTargetAbsent(pid int, expectedIdentity string) error {
	return proveLinuxSupervisorProcessAbsent("target", pid, expectedIdentity)
}
