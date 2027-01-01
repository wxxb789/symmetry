// Package execution owns the Supervised Run lifecycle of ADR 0005: journaled
// admission, lease renewal, the supervised launch, the Stop Proof, post-stop
// evidence, Writer Lock release and exactly one terminal (or NoLaunchStop for a
// Run that never started), plus the replay of whatever a crash left behind.
//
// A caller admits a Run, supplies what to launch and what success means, and
// closes it:
//
//	run, err := engine.Admit(ctx, workroomID, request)
//	exit, err := run.Supervise(ctx, execution.Process{Plan: plan})
//	err = run.Release(ctx)                  // writers only; no-op otherwise
//	err = run.Settle(ctx, terminal)         // or run.HandOffTerminal()
//	err = run.Close(ctx, err, unfinished)   // settles anything left open
//
// SQLite is the only authority for occupancy and receipts; the package holds no
// durable state of its own.
package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

// Store is the durable local state the lifecycle reads and writes.
type Store interface {
	Path() string
	VerifyAndBindEnrollmentScope(ctx context.Context, scope string) error

	ReserveAdmission(ctx context.Context, a state.AdmissionJournal) (state.AdmissionJournal, error)
	BindAdmission(ctx context.Context, a state.AdmissionJournal, runID string, writer bool, receipt []byte) error
	RefuseAdmission(ctx context.Context, a state.AdmissionJournal) error
	PendingAdmission(ctx context.Context, claimID string) (state.AdmissionJournal, bool, error)
	PendingAdmissions(ctx context.Context) ([]state.AdmissionJournal, error)
	LaunchingAdmissions(ctx context.Context) ([]state.AdmissionJournal, error)

	RegisteredWorktreePath(ctx context.Context, worktreeID string) (string, error)
	WorktreeLockFor(ctx context.Context, worktreeID string) (*state.WorktreeLock, bool, error)
	SetWriterLaunch(ctx context.Context, worktreeID, runID, claimID string, launching bool) error
	RecordNoLaunchStop(ctx context.Context, worktreeID, runID, claimID string, body []byte) error
	RecordFailedLaunchStop(ctx context.Context, worktreeID, runID, claimID string, body []byte) error
	AckNoLaunchStop(ctx context.Context, a state.AdmissionJournal) error

	RecordWriterStop(ctx context.Context, release state.WorktreeRelease) error
	AcknowledgeWriterStop(ctx context.Context, release state.WorktreeRelease) error
	WorktreeReleaseFor(ctx context.Context, worktreeID, ownerRunID string) (*state.WorktreeRelease, error)
	PendingWorktreeReleases(ctx context.Context) ([]state.WorktreeRelease, error)
	PendingEvidenceWorktreeReleases(ctx context.Context) ([]state.WorktreeRelease, error)
	MarkWorktreeReleaseAttempted(ctx context.Context, worktreeID, ownerRunID string, at time.Time) error
	WorktreeEvidenceBody(ctx context.Context, release state.WorktreeRelease) ([]byte, error)
	JournalWorktreeEvidence(ctx context.Context, release state.WorktreeRelease, body []byte) error
	MarkWorktreeReleaseEvidenceReady(ctx context.Context, release state.WorktreeRelease) error

	SwitchSeedAttempt(ctx context.Context, switchID string) (*state.SwitchSeedAttempt, error)
}

// Control is the server surface the lifecycle calls directly. Terminals go
// through Receipts.
type Control interface {
	AdmitWorkroomRequestBody(ctx context.Context, instanceToken, workroomID string, body []byte) (*control.AdmittedRun, error)
	RenewRun(ctx context.Context, runToken, runID string, request control.RunProgressRequest) (*control.RunProgressReceipt, error)
	ReleaseWorktree(ctx context.Context, instanceToken, instanceID, localWorktreeID string, body []byte) (*control.WorktreeAck, error)
	StopUnlaunchedWorktree(ctx context.Context, instanceToken, instanceID, localWorktreeID string, body []byte) (*control.WorktreeAck, error)
	UpdateDiffProjection(ctx context.Context, instanceToken, taskID string, body []byte) error
}

// Receipts journals a receipt before its first send; *outbox.Outbox implements it.
type Receipts interface {
	Journal(ctx context.Context, messages ...outbox.Message) ([]outbox.Entry, error)
	Send(ctx context.Context, entry outbox.Entry) (outbox.Delivery, error)
}

// Engine binds the lifecycle to one enrolled instance. All fields are required.
type Engine struct {
	Store    Store
	Control  Control
	Receipts Receipts
	// InstanceID and Token are the enrolled instance identity used for
	// occupancy calls and every replay.
	InstanceID      string
	Token           string
	EnrollmentScope string
	// Scrub is the mandatory egress boundary for every body built here.
	Scrub func([]byte) ([]byte, error)

	// captureWaiting, set only by tests, observes an evidence capture about to
	// wait for the current holder of the worktree.
	captureWaiting func()
	// superviseRun, set only by tests, stands in for supervise.Run to produce
	// outcomes the OS will not, such as an exit without a Stop Proof.
	superviseRun func(context.Context, supervise.Plan) (supervise.Outcome, error)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
