package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// receiptStore holds one journaled stop and the lock over its worktree. Any
// other store call, and any Control call, panics.
type receiptStore struct {
	Store
	release *state.WorktreeRelease
	lock    *state.WorktreeLock
}

func (s receiptStore) WorktreeReleaseFor(context.Context, string, string) (*state.WorktreeRelease, error) {
	return s.release, nil
}

func (s receiptStore) WorktreeLockFor(context.Context, string) (*state.WorktreeLock, bool, error) {
	return s.lock, s.lock != nil, nil
}

func TestNoReleaseIsSentWithoutTheExactJournaledProof(t *testing.T) {
	t.Parallel()
	proven := func(change func(*state.WorktreeRelease)) *state.WorktreeRelease {
		r := &state.WorktreeRelease{WorktreeID: "wt", OwnerRunID: "run", ClaimID: "claim", OSMechanism: "windows_job_object", Pid: 7}
		change(r)
		return r
	}
	unchanged := func(*state.WorktreeRelease) {}
	cases := []struct {
		name    string
		release *state.WorktreeRelease
		lock    *state.WorktreeLock
		claim   string
		want    error
	}{
		{name: "no receipt", claim: "claim", want: state.ErrWorktreeReleaseNotProven},
		{name: "another claim", release: proven(unchanged), claim: "other", want: state.ErrWorktreeReleaseNotProven},
		{name: "no claim", release: proven(unchanged), want: state.ErrWorktreeReleaseNotProven},
		{name: "no pid", release: proven(func(r *state.WorktreeRelease) { r.Pid = 0 }), claim: "claim", want: state.ErrWorktreeReleaseNotProven},
		{name: "no mechanism", release: proven(func(r *state.WorktreeRelease) { r.OSMechanism = "" }), claim: "claim", want: state.ErrWorktreeReleaseNotProven},
		{name: "successor claim of the same run", release: proven(unchanged), claim: "claim",
			lock: &state.WorktreeLock{OwnerRunID: "run", ClaimID: "successor"}, want: state.ErrWorktreeLockOwner},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := &Engine{Store: receiptStore{release: tc.release, lock: tc.lock}}
			if err := e.releaseWriter(context.Background(), "wt", "run", tc.claim); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestStopRefusalsAreLabelledByCatalogCodeAndStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status int
		code   gen.ErrorCode
		want   string
	}{
		{409, gen.ErrorStopProofMismatch, "stop refused (retry=" + string(gen.ErrorRetry[gen.ErrorStopProofMismatch])},
		{422, gen.ErrorUnprovenStop, "stop refused (retry=" + string(gen.ErrorRetry[gen.ErrorUnprovenStop])},
		{409, gen.ErrorSwitchInProgress, "stop must be settled by the active switch"},
		{400, gen.ErrorStopProofMismatch, "unclassified stop response"},
		{409, "not_in_catalog", "unclassified stop response"},
		{503, gen.ErrorEnrollmentRateLimited, ""},
		{401, gen.ErrorUnauthorizedCredentialClass, ""},
	}
	for _, tc := range cases {
		refusal := &control.APIError{Status: tc.status, Code: string(tc.code)}
		got := classifyStopRejection(refusal)
		var typed *control.APIError
		if !errors.As(got, &typed) || typed != refusal {
			t.Errorf("%d %s lost its typed error: %v", tc.status, tc.code, got)
		}
		if tc.want == "" && got != error(refusal) || tc.want != "" && !strings.Contains(got.Error(), tc.want) {
			t.Errorf("%d %s = %q, want %q", tc.status, tc.code, got, tc.want)
		}
	}
}

func TestOnlyProvableNonCommitDropsAnAdmission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status        int
		code          string
		first, replay bool
	}{
		{409, string(gen.ErrorBindingMismatch), true, true},
		{422, string(gen.ErrorBindingRequired), true, true},
		{400, string(gen.ErrorBindingMismatch), false, false},
		// On replay these may name the Run the lost ACK committed.
		{409, string(gen.ErrorRunAlreadyActive), true, false},
		{409, string(gen.ErrorRunNotActive), true, false},
		{404, string(gen.ErrorNoRunnableRequest), true, false},
		{409, string(gen.ErrorIdempotencyConflict), true, false},
		{503, string(gen.ErrorEnrollmentRateLimited), false, false},
		{401, string(gen.ErrorUnauthorizedCredentialClass), false, false},
		{409, "not_in_catalog", false, false},
	}
	for _, tc := range cases {
		refusal := &control.APIError{Status: tc.status, Code: tc.code}
		if got := isDefinitiveAdmissionRefusal(refusal, true); got != tc.first {
			t.Errorf("first send %d %s = %v", tc.status, tc.code, got)
		}
		if got := isDefinitiveAdmissionRefusal(refusal, false); got != tc.replay {
			t.Errorf("replay %d %s = %v", tc.status, tc.code, got)
		}
	}
	for name, err := range map[string]error{
		"transport":     &control.APIError{Cause: errors.New("reset")},
		"unreadable":    &control.APIError{Status: 409, Code: string(gen.ErrorBindingMismatch), BodyReadErr: errors.New("cut")},
		"ambiguous 2xx": &control.APIError{Status: 200, AmbiguousResponse: true},
	} {
		if isDefinitiveAdmissionRefusal(err, true) {
			t.Errorf("%s treated as a definitive refusal", name)
		}
	}
}

func TestEvidenceRefusesAReceiptThatChangedOrVanished(t *testing.T) {
	t.Parallel()
	pending := &state.WorktreeRelease{WorktreeID: "wt-changed", OwnerRunID: "run", ClaimID: "claim", EvidencePending: true}
	for name, current := range map[string]*state.WorktreeRelease{
		"vanished":      nil,
		"claim changed": {WorktreeID: "wt-changed", OwnerRunID: "run", ClaimID: "successor"},
	} {
		e := &Engine{Store: receiptStore{release: current}}
		if _, err := e.reconcileEvidence(context.Background(), pending); !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
