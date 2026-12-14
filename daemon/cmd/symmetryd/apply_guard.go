package main

import (
	"github.com/wxxb789/symmetry/daemon/internal/inproc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// mergeApplyGuard serializes one proposal apply inside the resident daemon.
var mergeApplyGuard = inproc.NewGuard()

// acquireMergeApplyGuard serializes one proposal apply. The guard is process
// local because the resident daemon is the only writer of local state; a live
// holder contradicts a durable `ErrMergeApplyInFlight` attempt.
func acquireMergeApplyGuard(proposalID string) (func(), error) {
	release, ok := mergeApplyGuard.TryAcquire("merge-apply:" + proposalID)
	if !ok {
		return nil, state.ErrMergeApplyInFlight
	}
	return release, nil
}
