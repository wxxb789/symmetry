package execution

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

// leaseRenewal owns one supervised lease Renew loop. Stop cancels the loop,
// waits for its exit, and returns any non-cancellation exit error.
type leaseRenewal struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	once   sync.Once
}

// startLeaseRenewal starts the supervisor-owned lease Renew loop for one admitted
// Run. The heartbeat never renews leases. Every non-cancellation exit is logged
// and surfaced by Stop instead of ending silently.
func (e *Engine) startLeaseRenewal(parent context.Context, admitted *control.AdmittedRun) *leaseRenewal {
	ctx, cancel := context.WithCancel(parent)
	renewal := &leaseRenewal{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(renewal.done)
		if err := e.renewLeaseLoop(ctx, admitted); err != nil {
			log.Printf("lease renewal for run %s exited: %v", admitted.RunID, err)
			renewal.err = err
		}
	}()
	return renewal
}

// Stop is safe to call more than once and returns the same result.
func (r *leaseRenewal) Stop() error {
	r.once.Do(func() {
		r.cancel()
		<-r.done
	})
	return r.err
}

func (e *Engine) renewLeaseLoop(ctx context.Context, admitted *control.AdmittedRun) error {
	deadline, ok := parseLeaseDeadline(admitted.LeaseExpiresAt)
	if !ok {
		deadline = time.Now().Add(defaultLeaseTTL)
	}

	request := control.RunProgressRequest{
		ClaimID: admitted.ClaimID,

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

		receipt, err := e.Control.RenewRun(ctx, admitted.RunToken, admitted.RunID, request)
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
