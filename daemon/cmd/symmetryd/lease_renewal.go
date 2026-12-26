package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

const (
	defaultLeaseTTL         = 600 * time.Second
	minLeaseRenewalInterval = 50 * time.Millisecond
	leaseRenewalDenominator = 3
	leaseRetryMinDelay      = time.Second
	leaseRetryMaxDelay      = 30 * time.Second
	leaseClockSkewAllowance = 5 * time.Second
)

// leaseRenewalHandle owns one supervised lease Renew loop. Stop cancels the loop,
// waits for its exit, and returns any non-cancellation exit error; Failures
// exposes the same error as soon as the loop exits on its own.
type leaseRenewalHandle struct {
	cancel   context.CancelFunc
	done     chan struct{}
	failures chan error
	err      error
	once     sync.Once
}

// startLeaseRenewal starts the supervisor-owned lease Renew loop for one admitted
// Run. The heartbeat never renews leases; this goroutine belongs to the code that
// owns the admitted Run. Every non-cancellation exit is logged and surfaced by
// Stop/Failures instead of ending silently.
func startLeaseRenewal(parent context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) *leaseRenewalHandle {
	handle := &leaseRenewalHandle{
		cancel:   func() {},
		done:     make(chan struct{}),
		failures: make(chan error, 1),
	}
	if parent == nil || rt == nil || rt.client == nil || admitted == nil || admitted.RunID == "" || admitted.RunToken == "" {
		close(handle.failures)
		close(handle.done)
		return handle
	}

	ctx, cancel := context.WithCancel(parent)
	handle.cancel = cancel

	go func() {
		err := renewLeaseLoop(ctx, rt, admitted)
		if err != nil {
			log.Printf("lease renewal for run %s exited: %v", admitted.RunID, err)
			handle.err = err
			handle.failures <- err
		}
		close(handle.failures)
		close(handle.done)
	}()

	return handle
}

// Stop cancels the loop, waits for it to exit, and reports any non-cancellation
// exit error. Calling Stop more than once is safe and returns the same result.
func (h *leaseRenewalHandle) Stop() error {
	if h == nil {
		return nil
	}
	h.once.Do(func() {
		h.cancel()
		<-h.done
	})
	return h.err
}

// Failures becomes readable with the loop's exit error (then closes); it closes
// without a value when the loop exits cleanly on cancellation.
func (h *leaseRenewalHandle) Failures() <-chan error {
	if h == nil {
		ch := make(chan error)
		close(ch)
		return ch
	}
	return h.failures
}

// joinLeaseRenewal stops the loop and folds a non-cancellation exit error into
// the caller's result so renewal failure is never silently discarded.
func joinLeaseRenewal(handle *leaseRenewalHandle, err error) error {
	if stopErr := handle.Stop(); stopErr != nil {
		return errors.Join(err, fmt.Errorf("lease renewal: %w", stopErr))
	}
	return err
}

func renewLeaseLoop(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) error {
	deadline, ok := parseLeaseDeadline(admitted.LeaseExpiresAt)
	if !ok {
		deadline = time.Now().Add(defaultLeaseTTL)
	}

	request := control.RunProgressRequest{
		ClaimID:         admitted.ClaimID,
		Generation:      admitted.Generation,
		RuntimeEpoch:    admitted.RuntimeEpoch,
		ObservedRoomSeq: admitted.SeedRoomSeq,
	}
	retryAttempt := 0

	for {
		if leaseDeadlinePassed(time.Now(), deadline) {
			return fmt.Errorf("lease renewal deadline passed for run %s", admitted.RunID)
		}
		wait := leaseRenewalWait(retryAttempt, time.Until(deadline))
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if leaseDeadlinePassed(time.Now(), deadline) {
			return fmt.Errorf("lease renewal deadline passed for run %s", admitted.RunID)
		}

		receipt, err := rt.client.RenewRun(ctx, admitted.RunToken, admitted.RunID, request)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if stopLeaseRenewal(err) {
				return fmt.Errorf("lease renewal rejected for run %s: %w", admitted.RunID, err)
			}
			retryAttempt++
			continue
		}
		retryAttempt = 0
		if receipt == nil {
			continue
		}
		if next, ok := parseLeaseDeadline(receipt.LeaseExpiresAt); ok {
			deadline = next
		}
	}
}

// leaseRenewalWait caps a retry backoff by the normal remaining/3 renewal interval
// so a near-deadline retry never skips the final attempt before lease expiry.
func leaseRenewalWait(retryAttempt int, remaining time.Duration) time.Duration {
	interval := leaseRenewalInterval(remaining)
	if retryAttempt > 0 {
		return min(leaseRetryDelay(retryAttempt), interval)
	}
	return interval
}

func leaseRenewalInterval(remaining time.Duration) time.Duration {
	if remaining <= 0 {
		return minLeaseRenewalInterval
	}
	interval := remaining / leaseRenewalDenominator
	if interval < minLeaseRenewalInterval {
		return minLeaseRenewalInterval
	}
	return interval
}

func leaseRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := leaseRetryMinDelay
	for step := 1; step < attempt && delay < leaseRetryMaxDelay; step++ {
		delay *= 2
		if delay > leaseRetryMaxDelay {
			delay = leaseRetryMaxDelay
		}
	}
	jitterSpan := int64(delay / 4)
	if jitterSpan <= 0 {
		return delay
	}
	return delay + time.Duration(time.Now().UnixNano()%jitterSpan)
}

func leaseDeadlinePassed(now, deadline time.Time) bool {
	return now.After(deadline.Add(leaseClockSkewAllowance))
}

func parseLeaseDeadline(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// stopLeaseRenewal classifies Renew failures: terminal/lease and definitive client
// rejections stop the loop; ambiguous, transport, throttled and server failures retry.
func stopLeaseRenewal(err error) bool {
	if err == nil {
		return false
	}
	var protocolErr *control.ProtocolError
	if !errors.As(err, &protocolErr) {
		return true
	}
	if protocolErr.Status == 408 || protocolErr.Status == 425 || protocolErr.Status == 429 {
		return false
	}
	if protocolErr.Status >= 400 && protocolErr.Status < 500 {
		return true
	}
	return !control.IsAmbiguous(err) && !control.IsRetryable(err)
}
