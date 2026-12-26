package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

const (
	defaultLeaseTTL         = 600 * time.Second
	minLeaseRenewalInterval = 50 * time.Millisecond
	leaseRenewalDenominator = 3
)

// startLeaseRenewal starts the supervisor-owned lease Renew loop for one admitted
// Run and returns a stop function that cancels the loop and waits for it to exit.
// The heartbeat never renews leases; this goroutine belongs to the code that owns
// the admitted Run.
func startLeaseRenewal(parent context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) func() {
	if parent == nil || rt == nil || rt.client == nil || admitted == nil || admitted.RunID == "" || admitted.RunToken == "" {
		return func() {}
	}

	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})

	go func() {
		defer close(done)
		renewLeaseLoop(ctx, rt, admitted)
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func renewLeaseLoop(ctx context.Context, rt *daemonRuntime, admitted *control.AdmittedRun) {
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

	for {
		timer := time.NewTimer(leaseRenewalInterval(time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		receipt, err := rt.client.RenewRun(ctx, admitted.RunToken, admitted.RunID, request)
		if err != nil {
			if ctx.Err() != nil || stopLeaseRenewal(err) {
				return
			}
			continue
		}
		if receipt == nil {
			continue
		}
		if next, ok := parseLeaseDeadline(receipt.LeaseExpiresAt); ok {
			deadline = next
		}
	}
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
	if protocolErr.Status == 408 || protocolErr.Status == 429 {
		return false
	}
	if protocolErr.Status >= 400 && protocolErr.Status < 500 {
		return true
	}
	return !control.IsAmbiguous(err) && !control.IsRetryable(err)
}
