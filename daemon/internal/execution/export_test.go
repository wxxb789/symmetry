package execution

import (
	"context"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

// Replay bounds each receipt at 2s of wall clock, which real Git evidence
// capture can exceed on a loaded Windows host. Tests of the bound itself run on
// a synctest clock and derive every duration from this value.
func init() {
	worktreeReleasePerReceiptTimeout = time.Minute
	stopJournalBackoff = 0
}

// ReconcileEvidence is the post-stop capture of a live command.
var ReconcileEvidence = (*Engine).reconcileEvidence

// OnCaptureWait observes an evidence capture about to wait for another one.
func OnCaptureWait(e *Engine, waiting func()) { e.captureWaiting = waiting }

// ReleaseWriter is the live command's release of one journaled stop.
var ReleaseWriter = (*Engine).releaseWriter

// MarkStarted stands in for Supervise in tests of what follows a journaled stop,
// which then need no process and no Git checkout.
func MarkStarted(r *Run) { r.started = true }

// StubSupervise replaces the process supervisor of e.
func StubSupervise(e *Engine, run func(context.Context, supervise.Plan) (supervise.Outcome, error)) {
	e.superviseRun = run
}
