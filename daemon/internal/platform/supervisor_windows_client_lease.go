//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
)

type processContainmentSupervisorLease struct {
	mutex      sync.Mutex
	endpoint   containmentSupervisorEndpoint
	waiter     *supervisorProcessWait
	ownerWrite *os.File
	stopped    bool
	released   bool
	receipt    *authority.StopReceipt
	closeErr   error
}

// Owns only pre-authority cleanup: it must not advertise durable authority or stop/release
// capabilities; jobContainment still releases the daemon-side Job handle when that attempt is unproven.
type processContainmentSupervisorPartialLease struct {
	lease *processContainmentSupervisorLease
}

func newPartialContainmentSupervisorLease(lease *processContainmentSupervisorLease) containmentSupervisorLease {
	if lease == nil {
		return nil
	}
	return &processContainmentSupervisorPartialLease{lease: lease}
}

func (lease *processContainmentSupervisorPartialLease) close(deadline time.Time) error {
	if lease == nil || lease.lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	return lease.lease.closePartial(deadline)
}

func (lease *processContainmentSupervisorPartialLease) closePartial(deadline time.Time) error {
	if lease == nil || lease.lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	return lease.lease.closePartial(deadline)
}

func (*processContainmentSupervisorPartialLease) partialContainmentSupervisorLease() {}

func (lease *processContainmentSupervisorPartialLease) renew(deadline time.Duration, sequence uint64) error {
	if lease == nil || lease.lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	return lease.lease.renew(deadline, sequence)
}

// Pre-authority cleanup only: never a stop/release request with an incomplete endpoint; retry
// killing/reaping the helper, while jobContainment releases the daemon-side Job independently.
func (lease *processContainmentSupervisorLease) closePartial(deadline time.Time) error {
	if lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	lease.mutex.Lock()
	if lease.released {
		lease.mutex.Unlock()
		return nil
	}
	lease.closeOwnerWriterLocked()
	waiter := lease.waiter
	lease.mutex.Unlock()
	if waiter == nil || waiter.process == nil {
		return errors.New("containment supervisor process handle is missing")
	}
	if err := killContainmentSupervisor(waiter, deadline); err != nil {
		return fmt.Errorf("terminate partial containment supervisor: %w", err)
	}
	lease.mutex.Lock()
	lease.released = true
	lease.mutex.Unlock()
	return nil
}

func (lease *processContainmentSupervisorLease) LeaseRenewalAvailable() bool {
	return lease != nil
}

func (lease *processContainmentSupervisorLease) RenewLease(deadline time.Duration, sequence uint64) error {
	return lease.renew(deadline, sequence)
}

func (lease *processContainmentSupervisorLease) supervisorAuthorityValue() authority.Supervisor {
	return authority.Supervisor{
		Version:            authority.SupervisorVersion,
		Secret:             lease.endpoint.Secret,
		LaunchToken:        lease.endpoint.LaunchToken,
		TargetPID:          lease.endpoint.TargetPID,
		TargetIdentity:     lease.endpoint.TargetIdentity,
		PipeToken:          lease.endpoint.Token,
		JobID:              lease.endpoint.JobID,
		SupervisorPID:      lease.endpoint.SupervisorPID,
		SupervisorIdentity: lease.endpoint.SupervisorIdentity,
	}
}

func (lease *processContainmentSupervisorLease) containmentAuthority() *authority.Supervisor {
	if lease == nil {
		return nil
	}
	value := lease.supervisorAuthorityValue()
	return &value
}

func (lease *processContainmentSupervisorLease) renew(deadline time.Duration, sequence uint64) error {
	if lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	if deadline <= 0 {
		return errors.New("containment supervisor lease deadline must be positive")
	}
	if sequence == 0 {
		return errors.New("containment supervisor lease sequence must be positive")
	}
	lease.mutex.Lock()
	defer lease.mutex.Unlock()
	if lease.stopped || lease.released {
		return errContainmentSupervisorLeaseStopped
	}
	if lease.waiter == nil || lease.waiter.process == nil {
		return errors.New("containment supervisor process handle is missing")
	}
	requestDeadline := time.Now().Add(containmentSupervisorConnectionPoll)
	response, err := requestContainmentSupervisorRenew(lease.endpoint, deadline, sequence, requestDeadline)
	if err != nil {
		return err
	}
	if err := validateSupervisorResponse(lease.endpoint, "renew", response); err != nil {
		return err
	}
	if response.Sequence != sequence {
		return fmt.Errorf("containment supervisor renewal sequence %d does not match %d", response.Sequence, sequence)
	}
	if response.Status != "renewed" && response.Status != "already_renewed" {
		if response.Status == "stopped" {
			return errContainmentSupervisorLeaseStopped
		}
		return fmt.Errorf("containment supervisor renew returned status %q", response.Status)
	}
	return nil
}

func (lease *processContainmentSupervisorLease) stop(deadline time.Time) (authority.StopReceipt, error) {
	if lease == nil {
		return authority.StopReceipt{}, errors.New("containment supervisor lease is missing")
	}
	lease.mutex.Lock()
	defer lease.mutex.Unlock()
	if lease.waiter == nil || lease.waiter.process == nil {
		return authority.StopReceipt{}, errors.New("containment supervisor process handle is missing")
	}
	if lease.receipt != nil {
		return *lease.receipt, nil
	}
	if lease.released {
		return authority.StopReceipt{}, errContainmentSupervisorStopReceiptUnavailable
	}
	response, err := requestContainmentSupervisor(lease.endpoint, "close", deadline)
	if err != nil {
		return authority.StopReceipt{}, err
	}
	if err := validateSupervisorResponse(lease.endpoint, "close", response); err != nil {
		return authority.StopReceipt{}, err
	}
	if response.Status != "stopped" || response.ActiveProcesses != 0 {
		return authority.StopReceipt{}, errors.New("containment supervisor close did not prove an empty Job")
	}
	receipt := supervisorStopReceiptFromResponse(response, response.Status)
	lease.receipt = &receipt
	lease.stopped = true
	return receipt, nil
}

func (lease *processContainmentSupervisorLease) release(deadline time.Time) error {
	if lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	lease.mutex.Lock()
	defer lease.mutex.Unlock()
	if lease.released {
		return nil
	}
	if lease.receipt == nil || !lease.receipt.ValidFor(lease.supervisorAuthorityValue()) {
		return errContainmentSupervisorStopReceiptUnavailable
	}
	response, err := requestContainmentSupervisor(lease.endpoint, "release", deadline)
	if err != nil {
		// The release response can be lost after the helper closed its Job handle; if the helper is
		// already gone, replay is safe because the receipt was persisted before this operation.
		if lease.waiterExitedLocked() {
			lease.released = true
			lease.closeOwnerWriterLocked()
			return nil
		}
		return err
	}
	if err := validateSupervisorResponse(lease.endpoint, "release", response); err != nil {
		return err
	}
	if response.Status != "released" || response.ActiveProcesses != 0 {
		return errors.New("containment supervisor release did not acknowledge an empty Job")
	}
	lease.released = true
	lease.closeOwnerWriterLocked()
	return nil
}

func (lease *processContainmentSupervisorLease) waiterExitedLocked() bool {
	if lease == nil || lease.waiter == nil || lease.waiter.done == nil {
		return false
	}
	lease.waiter.ensureStarted()
	select {
	case <-lease.waiter.done:
		return true
	default:
		return false
	}
}

func (lease *processContainmentSupervisorLease) close(deadline time.Time) error {
	if lease == nil {
		return errors.New("containment supervisor lease is missing")
	}
	lease.mutex.Lock()
	if lease.closeErr != nil {
		err := lease.closeErr
		lease.mutex.Unlock()
		return err
	}
	if lease.released {
		lease.mutex.Unlock()
		return nil
	}
	lease.mutex.Unlock()

	if _, err := lease.stop(deadline); err != nil {
		lease.mutex.Lock()
		lease.closeErr = err
		lease.closeOwnerWriterLocked()
		lease.mutex.Unlock()
		// Used only while containment setup is aborted before durable authority: the caller owns the Job
		// and will terminate the target, so reap the helper so no orphan remains.
		_ = lease.waiter.killAndWait(deadline)
		return err
	}
	if err := lease.release(deadline); err != nil {
		lease.mutex.Lock()
		lease.closeErr = err
		lease.closeOwnerWriterLocked()
		lease.mutex.Unlock()
		_ = lease.waiter.killAndWait(deadline)
		return err
	}
	return nil
}

func (lease *processContainmentSupervisorLease) closeOwnerWriterLocked() {
	if lease == nil || lease.ownerWrite == nil {
		return
	}
	_ = lease.ownerWrite.Close()
	lease.ownerWrite = nil
}
