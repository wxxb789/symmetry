package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

type readOnlySummary struct {
	Branch       string `json:"branch"`
	Head         string `json:"head"`
	Dirty        bool   `json:"dirty"`
	ChangedPaths int    `json:"changed_paths"`
}

type registrationBody struct {
	SchemaVersion    string           `json:"schema_version"`
	InstanceID       string           `json:"instance_id"`
	WorktreeID       string           `json:"worktree_id"`
	GitDirFSID       string           `json:"git_dir_fs_id"`
	ToplevelFSID     string           `json:"toplevel_fs_id"`
	GitCommonDirFSID string           `json:"git_common_dir_fs_id"`
	Toplevel         string           `json:"toplevel"`
	GitDir           string           `json:"git_dir"`
	DisplayPath      string           `json:"display_path"`
	ReadOnly         *readOnlySummary `json:"read_only,omitempty"`
}

type claimBody struct {
	SchemaVersion   string `json:"schema_version"`
	LocalWorktreeID string `json:"local_worktree_id"`
	OwnerRunID      string `json:"owner_run_id"`
	OwnerSessionID  string `json:"owner_session_id"`
	AccessMode      string `json:"access_mode"`
	ClaimID         string `json:"claim_id,omitempty"`
	Generation      int64  `json:"generation,omitempty"`
	RuntimeEpoch    *int64 `json:"runtime_epoch,omitempty"`
	LaunchID        string `json:"launch_id,omitempty"`
	ReceiptID       string `json:"receipt_id,omitempty"`
}

type releaseBody struct {
	SchemaVersion   string        `json:"schema_version"`
	LocalWorktreeID string        `json:"local_worktree_id"`
	OwnerRunID      string        `json:"owner_run_id"`
	OwnerSessionID  string        `json:"owner_session_id"`
	ClaimID         string        `json:"claim_id,omitempty"`
	Generation      int64         `json:"generation,omitempty"`
	RuntimeEpoch    *int64        `json:"runtime_epoch,omitempty"`
	LaunchID        string        `json:"launch_id,omitempty"`
	StopProof       stopProofBody `json:"stop_proof"`
}

type stopProofBody struct {
	WaitStopped bool   `json:"wait_stopped"`
	OSMechanism string `json:"os_mechanism"`
	LaunchID    string `json:"launch_id,omitempty"`
	ReceiptID   string `json:"receipt_id,omitempty"`
}

type heartbeatClaim struct {
	State          string  `json:"state"`
	OwnerRunID     *string `json:"owner_run_id"`
	OwnerSessionID *string `json:"owner_session_id"`
}

type heartbeatWorktree struct {
	LocalWorktreeID string          `json:"local_worktree_id"`
	Claim           heartbeatClaim  `json:"claim"`
	ReadOnly        readOnlySummary `json:"read_only"`
	ReportedAt      string          `json:"reported_at,omitempty"`
}

type driftPayload struct {
	Missing         []string `json:"missing"`
	Modified        []string `json:"modified"`
	Untracked       []string `json:"untracked"`
	PendingApproval []string `json:"pending_approval"`
	MergeRequired   []string `json:"merge_required"`
}

type provenancePayload struct {
	ArtifactID       string `json:"artifact_id"`
	Kind             string `json:"kind"`
	Scope            string `json:"scope"`
	TargetPath       string `json:"target_path"`
	BundleRevisionID string `json:"bundle_revision_id"`
	ContentSHA256    string `json:"content_sha256"`
	ReceivedAt       string `json:"received_at"`
	Summary          string `json:"summary"`
}

type heartbeatProjection struct {
	BundleRevisionID      *string             `json:"bundle_revision_id"`
	ManifestSHA256        *string             `json:"manifest_sha256"`
	Drift                 driftPayload        `json:"drift"`
	Provenance            []provenancePayload `json:"provenance"`
	PendingMergeProposals int                 `json:"pending_merge_proposals"`
}

type heartbeatBody struct {
	SchemaVersion string              `json:"schema_version"`
	InstanceID    string              `json:"instance_id"`
	GeneratedAt   string              `json:"generated_at"`
	Worktrees     []heartbeatWorktree `json:"worktrees"`
	Harnesses     []harness.Report    `json:"harnesses"`
	Harness       heartbeatProjection `json:"harness"`
}

func summarizeWorktree(ctx context.Context, dir string) (readOnlySummary, worktreeid.Identity, error) {
	identity, err := worktreeid.Resolve(ctx, dir)
	if err != nil {
		return readOnlySummary{}, worktreeid.Identity{}, err
	}

	summary := readOnlySummary{}
	head, branch, err := worktreeid.ReadOnlyGitHead(ctx, identity)
	if err != nil {
		return readOnlySummary{}, identity, err
	}
	summary.Head, summary.Branch = head, branch

	status, err := worktreeid.ReadOnlyGitStatus(ctx, dir)
	if err != nil {
		return readOnlySummary{}, identity, err
	}
	summary.ChangedPaths, summary.Dirty = countStatusEntries(status)
	return summary, identity, nil
}

func countStatusEntries(status []byte) (int, bool) {
	count := 0
	for _, entry := range strings.Split(string(status), "\x00") {
		if strings.TrimSpace(entry) != "" {
			count++
		}
	}
	return count, count > 0
}

func runProbe(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	timeout := flags.Duration("timeout", harness.DefaultProbeTimeout, "per-probe deadline")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 || *timeout > harness.MaxProbeTimeout {
		return fmt.Errorf("probe timeout must be positive and at most %s", harness.MaxProbeTimeout)
	}

	reports, err := registry.Default().Discover(ctx, harness.Options{Timeout: *timeout})
	if err != nil {
		return err
	}
	return writeJSON(stdout, reports)
}

func runWorktree(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("worktree requires a subcommand: register|status")
	}

	switch args[0] {
	case "status":
		return runWorktreeStatus(ctx, args[1:], stdout)
	case "register":
		return runWorktreeRegister(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown worktree subcommand %q", args[0])
	}
}

func runWorktreeStatus(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("worktree status", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	if err := flags.Parse(args); err != nil {
		return err
	}

	summary, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"worktree_id":          identity.WorktreeID,
		"toplevel":             identity.Toplevel,
		"git_dir":              identity.GitDir,
		"git_dir_fs_id":        identity.GitDirFSID,
		"toplevel_fs_id":       identity.ToplevelFSID,
		"git_common_dir_fs_id": identity.CommonDirFSID,
		"read_only":            summary,
	})
}

func runWorktreeRegister(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("worktree register", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	if err := flags.Parse(args); err != nil {
		return err
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	summary, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}
	ack, err := registerWorktree(ctx, runtime, identity, summary)
	if err != nil {
		return err
	}
	return writeJSON(stdout, ack)
}

func registerWorktree(
	ctx context.Context,
	runtime *daemonRuntime,
	identity worktreeid.Identity,
	summary readOnlySummary,
) (*state.Worktree, error) {
	worktree := state.Worktree{
		WorktreeID:       identity.WorktreeID,
		GitDirFSID:       identity.GitDirFSID,
		ToplevelFSID:     identity.ToplevelFSID,
		GitCommonDirFSID: identity.CommonDirFSID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		DisplayPath:      identity.Toplevel,
	}
	if err := runtime.store.RegisterWorktree(ctx, worktree); err != nil {
		return nil, err
	}

	body, err := json.Marshal(registrationBody{
		SchemaVersion:    "symmetry.v2.worktree_registration",
		InstanceID:       runtime.instanceID(),
		WorktreeID:       identity.WorktreeID,
		GitDirFSID:       identity.GitDirFSID,
		ToplevelFSID:     identity.ToplevelFSID,
		GitCommonDirFSID: identity.CommonDirFSID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		DisplayPath:      identity.Toplevel,
		ReadOnly:         &summary,
	})
	if err != nil {
		return nil, err
	}
	scrubbed, err := runtime.scrubStructured(body)
	if err != nil {
		return nil, err
	}
	if _, err := runtime.client.RegisterWorktree(ctx, runtime.token, runtime.instanceID(), identity.WorktreeID, scrubbed); err != nil {
		return nil, err
	}
	if err := runtime.store.MarkWorktreesReported(ctx, []string{identity.WorktreeID}, utcNow()); err != nil {
		return nil, err
	}
	return &worktree, nil
}

func runClaim(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("claim", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	runID := flags.String("run", "", "owning run id")
	session := flags.String("session", "", "owning harness session id")
	claimID := flags.String("claim", "", "authoritative run claim id")
	generation := flags.Int64("generation", 0, "authoritative run generation")
	runtimeEpoch := flags.Int64("runtime-epoch", 0, "authoritative lease runtime epoch")
	launchID := flags.String("launch", "", "physical launch incarnation id")
	receiptID := flags.String("receipt", "", "optional deterministic stop receipt id")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runID == "" || *session == "" || *claimID == "" || *generation <= 0 || *launchID == "" {
		return errors.New("claim requires --run, --session, --claim, --generation (>0), and --launch")
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	_, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}

	ack, err := claimWriterWithOptions(ctx, runtime, identity.WorktreeID, *runID, *session, claimWriterOptions{
		LaunchID:           *launchID,
		ReceiptID:          *receiptID,
		ClaimID:            *claimID,
		Generation:         *generation,
		RuntimeEpoch:       *runtimeEpoch,
		HasEpoch:           true,
		ReconcileAdmitting: true,
	})
	if err != nil {
		return err
	}
	return writeJSON(stdout, ack)
}

// claimWriterOptions carries optional fence and physical launch incarnation
// identity so supervised launches bind exclusively to one OS process tree.
type claimWriterOptions struct {
	LaunchID     string
	ReceiptID    string
	ClaimID      string
	Generation   int64
	RuntimeEpoch int64
	HasEpoch     bool
	// ReconcileAdmitting allows exact retry of an interrupted `admitting` row
	// (whose Control ACK was lost before StartTree was ever authorized). When
	// true and an `admitting` row exists for the exact same owner+fence, its
	// persisted LaunchID is reused so Control's claim reconciles idempotently,
	// and an atomic CAS (`admitting -> starting`) ensures only one winner ever
	// obtains the right to start a child process.
	ReconcileAdmitting bool
}

func claimWriterWithOptions(
	ctx context.Context,
	runtime *daemonRuntime,
	worktreeID, runID, session string,
	opts claimWriterOptions,
) (*state.WorktreeLock, error) {
	if opts.LaunchID == "" || opts.ClaimID == "" || opts.Generation <= 0 {
		return nil, errors.New("writer claim requires non-empty launch_id, claim_id, and generation")
	}
	receiptID := strings.TrimSpace(opts.ReceiptID)
	if receiptID == "" {
		receiptID = "rcpt-" + opts.LaunchID
	}
	lock := state.WorktreeLock{
		WorktreeID:     worktreeID,
		OwnerRunID:     runID,
		OwnerSessionID: session,
		LaunchID:       opts.LaunchID,
		ReceiptID:      receiptID,
		ClaimID:        opts.ClaimID,
		Generation:     opts.Generation,
		RuntimeEpoch:   opts.RuntimeEpoch,
		LaunchState:    state.LaunchStateAdmitting,
		State:          "writer",
	}
	// Exclusively admit this physical launch incarnation in SQLite BEFORE
	// contacting Control or starting a child process so two concurrent launches
	// for the same owner can never both start processes.
	if opts.ReconcileAdmitting {
		admitted, err := runtime.store.ReconcileAdmittingWorktreeLock(ctx, lock)
		if err != nil {
			return nil, err
		}
		lock = admitted
		if lock.ReceiptID == "" {
			lock.ReceiptID = "rcpt-" + lock.LaunchID
		}
	} else {
		if err := runtime.store.AcquireWorktreeLock(ctx, lock); err != nil {
			return nil, err
		}
	}

	epoch := opts.RuntimeEpoch
	req := claimBody{
		SchemaVersion:   "symmetry.v2.worktree_claim",
		LocalWorktreeID: worktreeID,
		OwnerRunID:      runID,
		OwnerSessionID:  session,
		AccessMode:      "writer",
		ClaimID:         opts.ClaimID,
		Generation:      opts.Generation,
		RuntimeEpoch:    &epoch,
		LaunchID:        lock.LaunchID,
		ReceiptID:       lock.ReceiptID,
	}
	body, err := json.Marshal(req)
	if err != nil {
		_ = runtime.store.AbortAdmittingWorktreeLock(ctx, worktreeID, runID, session, lock.LaunchID)
		return nil, err
	}
	scrubbed, err := runtime.scrubStructured(body)
	if err != nil {
		_ = runtime.store.AbortAdmittingWorktreeLock(ctx, worktreeID, runID, session, lock.LaunchID)
		return nil, err
	}
	if _, err := runtime.client.ClaimWorktree(ctx, runtime.token, runtime.instanceID(), scrubbed); err != nil {
		// Roll back the local reservation ONLY when this caller created a
		// fresh `admitting` row (not a replay of an already-persisted
		// admitting incarnation where an earlier attempt may have committed on
		// Control), AND only on a definite Control 4xx rejection, AND strictly
		// guarded to `(worktree_id, run_id, session, launch_id, admitting)` so
		// a losing concurrent replay can never delete a winner's `starting` or
		// `started` row.
		var apiErr *control.APIError
		if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && lock.LaunchID == opts.LaunchID {
			_ = runtime.store.AbortAdmittingWorktreeLock(ctx, worktreeID, runID, session, lock.LaunchID)
		}
		return nil, err
	}

	// Single atomic winner CAS: `admitting -> starting`. Even if two callers
	// reconciled an `admitting` row concurrently, only the sole CAS winner may
	// proceed to launch a child process tree.
	if err := runtime.store.TransitionWorktreeLockLaunchState(ctx, worktreeID, runID, session, lock.LaunchID, state.LaunchStateAdmitting, state.LaunchStateStarting); err != nil {
		return nil, err
	}
	lock.LaunchState = state.LaunchStateStarting
	return &lock, nil
}

func runRelease(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	runID := flags.String("run", "", "owning run id")
	session := flags.String("session", "", "owning harness session id")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runID == "" || *session == "" {
		return errors.New("release requires --run and --session")
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	_, identity, err := summarizeWorktree(ctx, *path)
	if err != nil {
		return err
	}

	released, err := releaseWriter(ctx, runtime, identity.WorktreeID, *runID, *session)
	if err != nil {
		return err
	}
	return writeJSON(stdout, released)
}

// releaseWriter clears a writer claim only from a durable supervisor stop
// receipt. The receipt is written after the OS proves the tree gone, so a lost
// Control response replays instead of silently losing the release.
func releaseWriter(
	ctx context.Context,
	runtime *daemonRuntime,
	worktreeID, runID, session string,
) (*state.WorktreeRelease, error) {
	receipt, err := runtime.store.WorktreeReleaseFor(ctx, worktreeID, runID)
	if err != nil {
		return nil, err
	}
	if receipt == nil {
		return nil, fmt.Errorf("%w: worktree %s run %s", state.ErrWorktreeReleaseNotProven, worktreeID, runID)
	}
	if receipt.OwnerSessionID != session {
		return nil, fmt.Errorf("%w: receipt belongs to session %s", state.ErrWorktreeLockOwner, receipt.OwnerSessionID)
	}
	if receipt.EvidencePending {
		if _, recErr := reconcilePendingWorktreeEvidence(ctx, runtime, receipt); recErr != nil {
			return nil, fmt.Errorf("%w: final worktree evidence capture still pending: %v", state.ErrWorktreeReleaseNotProven, recErr)
		}
		receipt.EvidencePending = false
	}
	if receipt.EvidencePending {
		return nil, fmt.Errorf("%w: final worktree evidence capture still pending", state.ErrWorktreeReleaseNotProven)
	}
	if receipt.OSMechanism == "" {
		return nil, state.ErrWorktreeReleaseNotProven
	}
	// Verify the stop receipt is bound to the active physical launch incarnation
	// (if any) so an old stop proof can never release a newer launch.
	if lock, found, err := runtime.store.WorktreeLockFor(ctx, worktreeID); err != nil {
		return nil, err
	} else if found && lock.OwnerRunID == runID && lock.LaunchID != "" && receipt.LaunchID != lock.LaunchID {
		return nil, fmt.Errorf("%w: receipt launch %q does not match active launch %q", state.ErrWorktreeReleaseNotProven, receipt.LaunchID, lock.LaunchID)
	}

	// Local run-env cleanup is authorized by the matching durable stop receipt
	// alone and MUST run independently of whether Control accepts the network
	// release (outage, 5xx, or permanent 409 fence rejection).
	purgeErr := purgeStaleLaunchRunEnv(runtime.enrollment.Scope(), receipt.OwnerRunID, receipt.LaunchID)
	if purgeErr != nil {
		purgeErr = fmt.Errorf("purge stopped launch run-env for run %s launch %s: %w", receipt.OwnerRunID, receipt.LaunchID, purgeErr)
	}
	if err := sendWorktreeRelease(ctx, runtime, receipt); err != nil {
		return nil, errors.Join(purgeErr, err)
	}
	if purgeErr != nil {
		return nil, purgeErr
	}
	if err := runtime.store.AcknowledgeWorktreeRelease(ctx, worktreeID, runID, receipt.LaunchID, receipt.ReceiptID, utcNow()); err != nil {
		return nil, err
	}
	return receipt, nil
}

// sendWorktreeRelease posts one proven stop and validates the ACK envelope.
func sendWorktreeRelease(ctx context.Context, runtime *daemonRuntime, receipt *state.WorktreeRelease) error {
	if receipt.AcknowledgedAt.IsZero() {
		if receipt.LaunchID == "" || receipt.ReceiptID == "" || receipt.ClaimID == "" || receipt.Generation <= 0 {
			return fmt.Errorf("%w: stop receipt is missing complete fence or receipt identity", state.ErrWorktreeReleaseNotProven)
		}
		epoch := receipt.RuntimeEpoch
		req := releaseBody{
			SchemaVersion:   "symmetry.v2.worktree_release",
			LocalWorktreeID: receipt.WorktreeID,
			OwnerRunID:      receipt.OwnerRunID,
			OwnerSessionID:  receipt.OwnerSessionID,
			ClaimID:         receipt.ClaimID,
			Generation:      receipt.Generation,
			RuntimeEpoch:    &epoch,
			LaunchID:        receipt.LaunchID,
			StopProof: stopProofBody{
				WaitStopped: true,
				OSMechanism: receipt.OSMechanism,
				LaunchID:    receipt.LaunchID,
				ReceiptID:   receipt.ReceiptID,
			},
		}
		body, err := json.Marshal(req)
		if err != nil {
			return err
		}
		scrubbed, err := runtime.scrubStructured(body)
		if err != nil {
			return err
		}
		if _, err := runtime.client.ReleaseWorktree(ctx, runtime.token, runtime.instanceID(), scrubbed); err != nil {
			return fmt.Errorf("worktree release for run %s is journaled; replay with `symmetryd release`: %w", receipt.OwnerRunID, err)
		}
	}
	return nil
}

// worktreeReleasePerReceiptTimeout bounds each individual remote release
// request during replay so a single stalled receipt can never consume the
// entire batch/heartbeat budget and starve later receipts.
var worktreeReleasePerReceiptTimeout = 2 * time.Second

// heartbeatReleaseReplayBudget bounds total remote worktree-release replay
// work per heartbeat tick.
var heartbeatReleaseReplayBudget = 5 * time.Second

// replayWorktreeReleases drains every proven stop Control has not acknowledged.
//
// Pass 1 runs strictly locally under ctx (independent of any remote batch
// timeout) across ALL pending receipts: any receipt that still matches (or has
// no conflicting) local lock incarnation has its launch-scoped run-env
// directory purged up front BEFORE any blocking network release request is
// issued, so a slow/stalled/failing release on receipt A can never block local
// cleanup for receipt B.
//
// Pass 2 delivers remote worktree release requests to Control with an
// independent per-receipt timeout (and optional outer remoteBudget) and rotates
// failed receipts via MarkWorktreeReleaseAttempted so a repeatedly stalled head
// receipt never starves later receipts within the same tick or across ticks.
func replayWorktreeReleases(ctx context.Context, runtime *daemonRuntime, stdout io.Writer) (int, error) {
	return replayWorktreeReleasesWithBudget(ctx, runtime, stdout, 0)
}

func replayWorktreeReleasesWithBudget(ctx context.Context, runtime *daemonRuntime, stdout io.Writer, remoteBudget time.Duration) (int, error) {
	var failures []error
	if pendingEvidence, evErr := runtime.store.PendingEvidenceWorktreeReleases(ctx); evErr != nil {
		failures = append(failures, evErr)
	} else {
		for i := range pendingEvidence {
			if _, rErr := reconcilePendingWorktreeEvidence(ctx, runtime, &pendingEvidence[i]); rErr != nil {
				failures = append(failures, rErr)
			}
		}
	}

	pending, err := runtime.store.PendingWorktreeReleases(ctx)
	if err != nil {
		return 0, errors.Join(append(failures, err)...)
	}

	type eligibleReceipt struct {
		receipt  state.WorktreeRelease
		purgeErr error
	}
	eligible := make([]eligibleReceipt, 0, len(pending))

	// Pass 1: verify lock incarnation and purge ALL eligible stopped run-env
	// directories locally before making any network calls.
	for _, receipt := range pending {
		if receipt.EvidencePending {
			continue
		}
		if lock, found, err := runtime.store.WorktreeLockFor(ctx, receipt.WorktreeID); err != nil {
			failures = append(failures, err)
			continue
		} else if found && lock.OwnerRunID == receipt.OwnerRunID && lock.LaunchID != "" && receipt.LaunchID != lock.LaunchID {
			continue
		}
		purgeErr := purgeStaleLaunchRunEnv(runtime.enrollment.Scope(), receipt.OwnerRunID, receipt.LaunchID)
		if purgeErr != nil {
			purgeErr = fmt.Errorf("purge stopped launch run-env for run %s launch %s: %w", receipt.OwnerRunID, receipt.LaunchID, purgeErr)
			failures = append(failures, purgeErr)
		}
		eligible = append(eligible, eligibleReceipt{receipt: receipt, purgeErr: purgeErr})
	}

	// Pass 2: deliver remote release notifications to Control.
	var batchDeadline time.Time
	if remoteBudget > 0 {
		batchDeadline = time.Now().Add(remoteBudget)
	}
	perReceiptCap := worktreeReleasePerReceiptTimeout
	released := 0
	attempted := 0
	for _, item := range eligible {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		current := item.receipt
		reqTimeout := perReceiptCap
		if !batchDeadline.IsZero() {
			remaining := time.Until(batchDeadline)
			if remaining <= 0 {
				failures = append(failures, context.DeadlineExceeded)
				break
			}
			// Never clip a subsequent receipt to less than a full per-receipt
			// timeout: stop before attempting it so its last_attempt_at stays
			// older than failed receipts in this batch and it runs FIRST with a
			// full per-receipt timeout on the next heartbeat.
			if attempted > 0 && perReceiptCap > 0 && remaining < perReceiptCap {
				failures = append(failures, context.DeadlineExceeded)
				break
			}
			if reqTimeout <= 0 || remaining < reqTimeout {
				reqTimeout = remaining
			}
		}
		attempted++
		reqCtx := ctx
		var cancelReq context.CancelFunc
		if reqTimeout > 0 {
			reqCtx, cancelReq = context.WithTimeout(ctx, reqTimeout)
		}
		sendErr := sendWorktreeRelease(reqCtx, runtime, &current)
		if cancelReq != nil {
			cancelReq()
		}
		if sendErr != nil {
			_ = runtime.store.MarkWorktreeReleaseAttempted(ctx, current.WorktreeID, current.OwnerRunID, current.LaunchID, current.ReceiptID, utcNow())
			failures = append(failures, sendErr)
			continue
		}
		if item.purgeErr != nil {
			_ = runtime.store.MarkWorktreeReleaseAttempted(ctx, current.WorktreeID, current.OwnerRunID, current.LaunchID, current.ReceiptID, utcNow())
			continue
		}
		if err := runtime.store.AcknowledgeWorktreeRelease(ctx, current.WorktreeID, current.OwnerRunID, current.LaunchID, current.ReceiptID, utcNow()); err != nil {
			failures = append(failures, err)
			continue
		}
		released++
		if stdout != nil {
			if _, err := fmt.Fprintf(stdout, "released %s run %s\n", current.WorktreeID, current.OwnerRunID); err != nil {
				return released, err
			}
		}
	}
	return released, errors.Join(failures...)
}

func runHeartbeat(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("heartbeat", flag.ContinueOnError)
	interval := flags.Duration("interval", 0, "periodic sync/heartbeat interval (0 = one-shot)")
	if err := flags.Parse(args); err != nil {
		return err
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	if *interval > 0 {
		return runSyncLoop(ctx, runtime, *interval, stdout)
	}

	ack, worktreeIDs, err := heartbeatOnce(ctx, runtime)
	if err != nil {
		return err
	}
	if err := runtime.store.MarkWorktreesReported(ctx, worktreeIDs, utcNow()); err != nil {
		return err
	}
	return writeJSON(stdout, ack)
}

// runSyncLoop runs startup sync + heartbeat immediately, then repeats on every
// tick (and retries on reconnect after transient errors) until ctx is canceled.
func runSyncLoop(ctx context.Context, runtime *daemonRuntime, interval time.Duration, stdout io.Writer) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	stopPresence, ensureFleetPresence := newFleetPresenceSupervisor(ctx, runtime)
	defer stopPresence()

	runOnce := func() {
		ack, worktreeIDs, err := heartbeatOnce(ctx, runtime)
		if err != nil {
			return
		}
		ensureFleetPresence(ack.TeamID)
		_ = runtime.store.MarkWorktreesReported(ctx, worktreeIDs, utcNow())
		pollAutomationTick(ctx, runtime, defaultAutomationDeps(runtime))
		if stdout != nil {
			_ = writeJSON(stdout, ack)
		}
	}

	runOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			runOnce()
		}
	}
}

// heartbeatOnce scrubs one heartbeat document, posts it, and pulls the bundle
// revision Control selects so a published revision reaches a healthy host
// without a manual `harness sync`.
//
// Pending worktree releases are replayed once per tick with a bounded remote
// budget after purging all eligible local run-env directories up front so a
// stalled release endpoint can neither block local cleanup nor hold up the
// heartbeat for a full client timeout cycle.
func heartbeatOnce(ctx context.Context, runtime *daemonRuntime) (*control.HeartbeatAck, []string, error) {
	_, _ = replayWorktreeReleasesWithBudget(ctx, runtime, nil, heartbeatReleaseReplayBudget)
	body, worktreeIDs, err := buildHeartbeat(ctx, runtime)
	if err != nil {
		return nil, nil, err
	}
	scrubbed, err := runtime.scrubStructured(body)
	if err != nil {
		return nil, nil, err
	}
	ack, err := runtime.client.Heartbeat(ctx, runtime.token, runtime.instanceID(), scrubbed)
	if err != nil {
		return nil, nil, err
	}
	if ack.Bundle != nil {
		if err := adoptSelectedBundle(ctx, runtime, ack.Bundle); err != nil {
			return nil, nil, err
		}
	}
	return ack, worktreeIDs, nil
}

// adoptSelectedBundle pulls the bundle revision Control reported as selected
// when it differs from the locally cached one.
func adoptSelectedBundle(ctx context.Context, runtime *daemonRuntime, selected *control.BundleSummary) error {
	cached, err := runtime.store.HarnessBundle(ctx)
	if err != nil {
		return err
	}
	if cached != nil && cached.RevisionID == selected.RevisionID && cached.ManifestSHA256 == selected.ManifestSHA256 {
		return nil
	}
	_, err = syncSelectedBundle(ctx, runtime)
	return err
}

func buildHeartbeat(ctx context.Context, runtime *daemonRuntime) ([]byte, []string, error) {
	worktrees, err := runtime.store.Worktrees(ctx)
	if err != nil {
		return nil, nil, err
	}
	locks, err := runtime.store.WorktreeLocks(ctx)
	if err != nil {
		return nil, nil, err
	}
	lockByWorktree := make(map[string]state.WorktreeLock, len(locks))
	for _, lock := range locks {
		lockByWorktree[lock.WorktreeID] = lock
	}

	reports := make([]heartbeatWorktree, 0, len(worktrees))
	worktreeIDs := make([]string, 0, len(worktrees))
	for _, worktree := range worktrees {
		if worktree.ReportedAt.IsZero() {
			if err := registerUnreportedWorktree(ctx, runtime, worktree); err != nil {
				// Isolate a replaced/unavailable unreported checkout instead of
				// aborting heartbeat reporting for all healthy worktrees.
				continue
			}
		}
		worktreeIDs = append(worktreeIDs, worktree.WorktreeID)

		summary, fresh, resolveErr := summarizeWorktree(ctx, worktree.Toplevel)
		if resolveErr != nil {
			// A replaced or missing checkout is reported unavailable under its own
			// registered identity instead of borrowing the old physical id.
			summary = readOnlySummary{}
		} else if fresh.WorktreeID != worktree.WorktreeID ||
			fresh.GitDirFSID != worktree.GitDirFSID ||
			fresh.ToplevelFSID != worktree.ToplevelFSID {
			summary = readOnlySummary{}
		}

		entry := heartbeatWorktree{
			LocalWorktreeID: worktree.WorktreeID,
			Claim:           heartbeatClaim{State: "unclaimed"},
			ReadOnly:        summary,
		}
		if !worktree.ReportedAt.IsZero() {
			entry.ReportedAt = worktree.ReportedAt.UTC().Format(time.RFC3339Nano)
		}
		if lock, ok := lockByWorktree[worktree.WorktreeID]; ok {
			ownerRun, ownerSession := lock.OwnerRunID, lock.OwnerSessionID
			entry.Claim = heartbeatClaim{State: "writer", OwnerRunID: &ownerRun, OwnerSessionID: &ownerSession}
		}
		reports = append(reports, entry)
	}

	discovered, err := registry.Default().Discover(ctx, harness.Options{})
	if err != nil {
		return nil, nil, err
	}

	projection, err := harnessProjection(ctx, runtime)
	if err != nil {
		return nil, nil, err
	}

	body, err := json.Marshal(heartbeatBody{
		SchemaVersion: "symmetry.v2.worktree_heartbeat",
		InstanceID:    runtime.instanceID(),
		GeneratedAt:   utcNow().Format(time.RFC3339Nano),
		Worktrees:     reports,
		Harnesses:     discovered,
		Harness:       projection,
	})
	return body, worktreeIDs, err
}

// registerUnreportedWorktree re-submits a durable local worktree that a previous
// registration attempt never got acknowledged, so a heartbeat repairs the
// Control row instead of failing on an unknown local id.
func registerUnreportedWorktree(ctx context.Context, runtime *daemonRuntime, worktree state.Worktree) error {
	identity := worktreeid.Identity{
		Toplevel:      worktree.Toplevel,
		GitDir:        worktree.GitDir,
		CommonDir:     worktree.GitDir,
		ToplevelFSID:  worktree.ToplevelFSID,
		GitDirFSID:    worktree.GitDirFSID,
		CommonDirFSID: worktree.GitCommonDirFSID,
		WorktreeID:    worktree.WorktreeID,
	}
	summary, resolved, err := summarizeWorktree(ctx, worktree.Toplevel)
	if err != nil {
		summary = readOnlySummary{}
		resolved = identity
	} else if resolved.WorktreeID != worktree.WorktreeID {
		return fmt.Errorf("worktree %s no longer resolves at %s", worktree.WorktreeID, worktree.Toplevel)
	}
	if _, err := registerWorktree(ctx, runtime, resolved, summary); err != nil {
		return fmt.Errorf("register unreported worktree %s: %w", worktree.WorktreeID, err)
	}
	return nil
}

func harnessProjection(ctx context.Context, runtime *daemonRuntime) (heartbeatProjection, error) {
	projection := heartbeatProjection{
		Drift:      emptyDriftPayload(),
		Provenance: []provenancePayload{},
	}

	managed, err := loadManagedState(ctx, runtime.store)
	if err != nil {
		return heartbeatProjection{}, err
	}
	for _, entry := range sortedProvenance(managed) {
		projection.Provenance = append(projection.Provenance, provenancePayload{
			ArtifactID:       entry.ArtifactID,
			Kind:             string(entry.Kind),
			Scope:            entry.Scope,
			TargetPath:       entry.TargetPath,
			BundleRevisionID: entry.BundleRevisionID,
			ContentSHA256:    entry.ContentSHA256,
			ReceivedAt:       entry.ReceivedAt.UTC().Format(time.RFC3339Nano),
			Summary:          entry.Summary(),
		})
	}

	proposals, err := runtime.store.Proposals(ctx)
	if err != nil {
		return heartbeatProjection{}, err
	}
	for _, proposal := range proposals {
		if proposal.State == "pending" || proposal.State == "consented" {
			projection.PendingMergeProposals++
		}
	}

	revision, cached, err := cachedRevision(ctx, runtime.store)
	if err != nil {
		if errors.Is(err, errNoCachedBundle) {
			return projection, nil
		}
		return heartbeatProjection{}, err
	}
	revisionID, manifest := cached.RevisionID, cached.ManifestSHA256
	projection.BundleRevisionID = &revisionID
	projection.ManifestSHA256 = &manifest

	report, err := computeDriftWithManaged(ctx, runtime.store, runtime.enrollment, revision, managed)
	if err != nil {
		return heartbeatProjection{}, err
	}
	projection.Drift = driftPayload{
		Missing:         nonNil(report.Missing),
		Modified:        nonNil(report.Modified),
		Untracked:       nonNil(report.Untracked),
		PendingApproval: nonNil(report.PendingApproval),
		MergeRequired:   nonNil(report.MergeRequired),
	}
	return projection, nil
}

func sortedProvenance(managed harnesssync.ManagedState) []harnesssync.ProvenanceEntry {
	entries := make([]harnesssync.ProvenanceEntry, 0, len(managed.Entries))
	for _, entry := range managed.Entries {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(left, right harnesssync.ProvenanceEntry) int {
		return strings.Compare(left.ArtifactID, right.ArtifactID)
	})
	return entries
}

func emptyDriftPayload() driftPayload {
	return driftPayload{
		Missing:         []string{},
		Modified:        []string{},
		Untracked:       []string{},
		PendingApproval: []string{},
		MergeRequired:   []string{},
	}
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func writeJSON(stdout io.Writer, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, string(encoded))
	return err
}
