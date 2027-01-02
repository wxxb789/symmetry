package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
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

type heartbeatClaim struct {
	State      string  `json:"state"`
	OwnerRunID *string `json:"owner_run_id"`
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

// heartbeatReleaseReplayBudget bounds total remote worktree-release replay
// work per heartbeat tick.
var heartbeatReleaseReplayBudget = 5 * time.Second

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

	signalBackground, stopBackground := startBackgroundWorker(ctx, runtime)
	defer stopBackground()

	runOnce := func() {
		ack, worktreeIDs, err := heartbeatOnce(ctx, runtime)
		if err != nil {
			return
		}
		ensureFleetPresence(ack.TeamID)
		_ = runtime.store.MarkWorktreesReported(ctx, worktreeIDs, utcNow())
		signalBackground()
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

// startBackgroundWorker runs the per-tick background pass off the heartbeat
// goroutine. The heartbeat loop only signals; a buffered capacity of one
// coalesces ticks while a pass is still executing.
func startBackgroundWorker(ctx context.Context, runtime *daemonRuntime) (func(), func()) {
	workerCtx, cancel := context.WithCancel(ctx)
	tick := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-tick:
				backgroundTick(workerCtx, runtime)
			}
		}
	}()

	signal := func() {
		select {
		case tick <- struct{}{}:
		default:
		}
	}
	stop := func() {
		cancel()
		wg.Wait()
	}
	return signal, stop
}

// backgroundTick is one background pass: replay the durable outbox, then run
// the optional automation. Replay belongs to the core; it must keep running
// whether or not any automation is configured.
func backgroundTick(ctx context.Context, rt *daemonRuntime) {
	drainOutbox(ctx, rt)
	pollAutomationTick(ctx, rt, defaultAutomationDeps(rt))
}

// drainOutbox replays every journaled receipt once. Unresolved rows stay
// pending for the next tick.
func drainOutbox(ctx context.Context, rt *daemonRuntime) {
	if rt == nil || rt.store == nil || rt.client == nil {
		return
	}
	report, err := rt.outbox().Drain(ctx, outbox.SkipOnFailure)
	if err != nil && ctx.Err() == nil {
		slog.Warn("outbox drain left receipts unresolved",
			"acknowledged", report.Acknowledged, "pending", report.Pending, "deferred", report.Deferred, "error", err)
	}
}

// heartbeatOnce scrubs one heartbeat document, posts it, and pulls the bundle
// revision Control selects so a published revision reaches a healthy host
// without a manual `harness sync`.
//
// Pending worktree releases are replayed once per tick with a bounded remote
// budget so a stalled release endpoint cannot hold up the heartbeat for a full
// client timeout cycle.
func heartbeatOnce(ctx context.Context, runtime *daemonRuntime) (*control.HeartbeatAck, []string, error) {
	if _, err := runtime.execution().ReplayReleases(ctx, nil, heartbeatReleaseReplayBudget); err != nil && ctx.Err() == nil {
		slog.Warn("worktree recovery remains pending", "error", err)
	}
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
	if len(ack.Reconcile) > 0 {
		if _, err := runtime.execution().ReplayReleases(ctx, nil, heartbeatReleaseReplayBudget); err != nil && ctx.Err() == nil {
			slog.Warn("worktree reconcile replay remains pending", "error", err)
		}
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
		if lock, ok := lockByWorktree[worktree.WorktreeID]; ok && lock.OwnerRunID != "" {
			ownerRun := lock.OwnerRunID
			entry.Claim = heartbeatClaim{State: "writer", OwnerRunID: &ownerRun}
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
