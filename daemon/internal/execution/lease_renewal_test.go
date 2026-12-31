package execution

import (
	"bytes"
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
)

// renewalControl records Renew calls and fails the first len(failures) of them.
type renewalControl struct {
	Control
	failures []error
	calls    []control.RunProgressRequest
	at       []time.Time
}

func (c *renewalControl) RenewRun(_ context.Context, token, runID string, request control.RunProgressRequest) (*control.RunProgressReceipt, error) {
	c.calls = append(c.calls, request)
	c.at = append(c.at, time.Now())
	if len(c.calls) <= len(c.failures) {
		return nil, c.failures[len(c.calls)-1]
	}
	return &control.RunProgressReceipt{RunID: runID, LeaseExpiresAt: time.Now().Add(30 * time.Second).Format(time.RFC3339Nano)}, nil
}

// leasedRun is an admitted Run whose 30s lease is being renewed.
func leasedRun(remote *renewalControl, leaseExpiresAt time.Time) *Run {
	admitted := &control.AdmittedRun{
		RunID: "run-leased", RunToken: "token", ClaimID: "claim", SeedRoomSeq: 9,
		LeaseExpiresAt: leaseExpiresAt.Format(time.RFC3339Nano),
	}
	e := &Engine{Control: remote}
	return &Run{AdmittedRun: admitted, engine: e, renewal: e.startLeaseRenewal(context.Background(), admitted), unguard: func() {}}
}

func TestLeaseIsRenewedUntilTheTerminalIsDecided(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		remote := &renewalControl{}
		run := leasedRun(remote, time.Now().Add(30*time.Second))
		time.Sleep(time.Minute)
		run.HandOffTerminal()
		renewed := len(remote.calls)
		time.Sleep(time.Minute)

		if renewed < 5 || len(remote.calls) != renewed {
			t.Fatalf("renewals = %d before the decision, %d after", renewed, len(remote.calls)-renewed)
		}
		for _, call := range remote.calls {
			if call.ClaimID != "claim" || call.ObservedRoomSeq != 9 {
				t.Fatalf("request = %+v", call)
			}
		}
		if err := run.Close(context.Background(), nil, Terminal{}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTransientRenewalFailuresAreRetriedWithinTheLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		transport := &control.APIError{Cause: errors.New("reset")}
		remote := &renewalControl{failures: []error{transport, transport}}
		run := leasedRun(remote, time.Now().Add(30*time.Second))
		start := time.Now()
		time.Sleep(20 * time.Second)
		run.HandOffTerminal()

		var gaps []time.Duration
		previous := start
		for _, at := range remote.at {
			gaps = append(gaps, at.Sub(previous))
			previous = at
		}
		// A third of the lease, then backoff of at least 1s that grows.
		if len(gaps) < 3 || gaps[0] != 10*time.Second || gaps[1] < time.Second || gaps[2] < 2*time.Second {
			t.Fatalf("gaps = %v", gaps)
		}
		if err := run.Close(context.Background(), nil, Terminal{}); err != nil {
			t.Fatal(err)
		}
	})
}

// Not parallel: it captures the process-wide logger.
func TestLostLeaseIsLoggedAndSurfacedByClose(t *testing.T) {
	cases := map[string]struct {
		failures []error
		expiry   time.Duration
		renews   int
		want     string
	}{
		"fatal rejection": {
			failures: []error{&control.APIError{Status: 409, Code: string(gen.ErrorLeaseExpired)}},
			expiry:   30 * time.Second, renews: 1, want: "rejected",
		},
		"deadline passed":   {expiry: -6 * time.Second, renews: 0, want: "deadline passed"},
		"within clock skew": {expiry: -4 * time.Second, renews: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(previous)
			synctest.Test(t, func(t *testing.T) {
				remote := &renewalControl{failures: tc.failures}
				run := leasedRun(remote, time.Now().Add(tc.expiry))
				run.settled = true
				time.Sleep(10*time.Second + time.Millisecond)
				synctest.Wait()

				err := run.Close(context.Background(), nil, Terminal{})
				if tc.want == "" {
					if err != nil || len(remote.calls) < tc.renews {
						t.Fatalf("renews = %d, error = %v", len(remote.calls), err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(remote.calls) != tc.renews {
					t.Fatalf("renews = %d, error = %v", len(remote.calls), err)
				}
				if !strings.Contains(logged.String(), "run-leased") {
					t.Fatalf("log = %q", logged.String())
				}
			})
		})
	}
}

func TestOnlyTransientRenewalFailuresAreRetried(t *testing.T) {
	t.Parallel()
	status := func(status int, code gen.ErrorCode) error {
		return &control.APIError{Status: status, Code: string(code)}
	}
	stops := map[string]error{
		"lease expired":            status(409, gen.ErrorLeaseExpired),
		"terminal already settled": status(409, gen.ErrorTerminalAlreadySettled),
		"unauthorized":             status(401, gen.ErrorUnauthorizedCredentialClass),
		"other client error":       status(404, ""),
		"not a protocol error":     errors.New("decode"),
	}
	retries := map[string]error{
		"transport":     &control.APIError{Cause: errors.New("reset")},
		"ambiguous 2xx": &control.APIError{Status: 200, AmbiguousResponse: true},
		"throttled":     status(429, ""),
		"server error":  status(500, gen.ErrorEnrollmentRateLimited),
	}
	for name, err := range stops {
		if !stopLeaseRenewal(err) {
			t.Errorf("%s: renewal must stop", name)
		}
	}
	for name, err := range retries {
		if stopLeaseRenewal(err) {
			t.Errorf("%s: renewal must retry", name)
		}
	}
}

func TestRetryBackoffIsBoundedAndCappedNearTheDeadline(t *testing.T) {
	t.Parallel()
	var delays []time.Duration
	for attempt := 1; attempt <= 8; attempt++ {
		base := min(time.Second<<(attempt-1), leaseRetryMaxDelay)
		delay := leaseRetryDelay(attempt)
		if delay < base || delay >= base+base/4 {
			t.Fatalf("attempt %d delay = %v, want %v plus bounded jitter", attempt, delay, base)
		}
		delays = append(delays, delay)
	}
	if !slices.IsSorted(delays[:5]) {
		t.Fatalf("delays do not grow: %v", delays)
	}
	if got := leaseRenewalWait(6, 9*time.Second); got != 3*time.Second {
		t.Fatalf("wait near the deadline = %v, want a third of what remains", got)
	}
}
