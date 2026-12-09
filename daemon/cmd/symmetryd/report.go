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

	"github.com/wxxb789/symmetry/daemon/internal/harness"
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
}

type releaseBody struct {
	SchemaVersion   string        `json:"schema_version"`
	LocalWorktreeID string        `json:"local_worktree_id"`
	OwnerRunID      string        `json:"owner_run_id"`
	OwnerSessionID  string        `json:"owner_session_id"`
	StopProof       stopProofBody `json:"stop_proof"`
}

type stopProofBody struct {
	WaitStopped bool   `json:"wait_stopped"`
	OSMechanism string `json:"os_mechanism"`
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

	reports, err := harness.Discover(ctx, harness.Options{Timeout: *timeout})
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(reports, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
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
	encoded, err := json.MarshalIndent(map[string]any{
		"worktree_id":    identity.WorktreeID,
		"toplevel":       identity.Toplevel,
		"git_dir":        identity.GitDir,
		"git_dir_fs_id":  identity.GitDirFSID,
		"toplevel_fs_id": identity.ToplevelFSID,
		"read_only":      summary,
	}, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
}

func runWorktreeRegister(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("worktree register", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	statePath := flags.String("state", "", "state database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	_ = statePath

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
	encoded, err := json.MarshalIndent(ack, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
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
		GitCommonDirFSID: identity.ToplevelFSID,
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
		GitCommonDirFSID: identity.ToplevelFSID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		DisplayPath:      identity.Toplevel,
		ReadOnly:         &summary,
	})
	if err != nil {
		return nil, err
	}
	if _, err := runtime.client.RegisterWorktree(ctx, runtime.token, runtime.instanceID(), identity.WorktreeID, body); err != nil {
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
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runID == "" || *session == "" {
		return errors.New("claim requires --run and --session")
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

	body, err := json.Marshal(claimBody{
		SchemaVersion:   "symmetry.v2.worktree_claim",
		LocalWorktreeID: identity.WorktreeID,
		OwnerRunID:      *runID,
		OwnerSessionID:  *session,
		AccessMode:      "writer",
	})
	if err != nil {
		return err
	}
	ack, err := runtime.client.ClaimWorktree(ctx, runtime.token, runtime.instanceID(), body)
	if err != nil {
		return err
	}

	if err := runtime.store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID:     identity.WorktreeID,
		OwnerRunID:     *runID,
		OwnerSessionID: *session,
		State:          "writer",
	}); err != nil {
		return fmt.Errorf("control admitted the claim but the local lock failed: %w", err)
	}

	encoded, err := json.MarshalIndent(ack, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
}

func runRelease(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	path := flags.String("path", ".", "path inside the worktree")
	runID := flags.String("run", "", "owning run id")
	session := flags.String("session", "", "owning harness session id")
	mechanism := flags.String("mechanism", "windows_job_object", "WaitStopped proof mechanism")
	waitStopped := flags.Bool("wait-stopped", false, "confirm the OS process tree is proven gone")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runID == "" || *session == "" {
		return errors.New("release requires --run and --session")
	}
	if !*waitStopped {
		return errors.New("release requires --wait-stopped; turn completion never releases a writer claim")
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

	if err := runtime.store.ReleaseWorktreeLock(ctx, identity.WorktreeID, *runID, *session, true); err != nil {
		return err
	}

	body, err := json.Marshal(releaseBody{
		SchemaVersion:   "symmetry.v2.worktree_release",
		LocalWorktreeID: identity.WorktreeID,
		OwnerRunID:      *runID,
		OwnerSessionID:  *session,
		StopProof:       stopProofBody{WaitStopped: true, OSMechanism: *mechanism},
	})
	if err != nil {
		return err
	}
	ack, err := runtime.client.ReleaseWorktree(ctx, runtime.token, runtime.instanceID(), body)
	if err != nil {
		return err
	}

	encoded, err := json.MarshalIndent(ack, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
}

func runHeartbeat(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("heartbeat", flag.ContinueOnError)
	if err := flags.Parse(args); err != nil {
		return err
	}

	runtime, err := openRuntime(ctx)
	if err != nil {
		return err
	}
	defer runtime.close()

	body, err := buildHeartbeat(ctx, runtime)
	if err != nil {
		return err
	}
	ack, err := runtime.client.Heartbeat(ctx, runtime.token, runtime.instanceID(), body)
	if err != nil {
		return err
	}

	reported := make([]string, 0)
	worktrees, err := runtime.store.Worktrees(ctx)
	if err != nil {
		return err
	}
	for _, worktree := range worktrees {
		reported = append(reported, worktree.WorktreeID)
	}
	if err := runtime.store.MarkWorktreesReported(ctx, reported, utcNow()); err != nil {
		return err
	}

	encoded, err := json.MarshalIndent(ack, "", "  ")
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(stdout, string(encoded))
	return writeErr
}

func buildHeartbeat(ctx context.Context, runtime *daemonRuntime) ([]byte, error) {
	worktrees, err := runtime.store.Worktrees(ctx)
	if err != nil {
		return nil, err
	}
	locks, err := runtime.store.WorktreeLocks(ctx)
	if err != nil {
		return nil, err
	}
	lockByWorktree := make(map[string]state.WorktreeLock, len(locks))
	for _, lock := range locks {
		lockByWorktree[lock.WorktreeID] = lock
	}

	reports := make([]heartbeatWorktree, 0, len(worktrees))
	for _, worktree := range worktrees {
		if worktree.ReportedAt.IsZero() {
			if err := registerUnreportedWorktree(ctx, runtime, worktree); err != nil {
				return nil, err
			}
		}

		summary, _, err := summarizeWorktree(ctx, worktree.Toplevel)
		if err != nil {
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

	discovered, err := harness.Discover(ctx, harness.Options{})
	if err != nil {
		return nil, err
	}

	projection, err := harnessProjection(ctx, runtime)
	if err != nil {
		return nil, err
	}

	return json.Marshal(heartbeatBody{
		SchemaVersion: "symmetry.v2.worktree_heartbeat",
		InstanceID:    runtime.instanceID(),
		GeneratedAt:   utcNow().Format(time.RFC3339Nano),
		Worktrees:     reports,
		Harnesses:     discovered,
		Harness:       projection,
	})
}

// registerUnreportedWorktree re-submits a durable local worktree that a previous
// registration attempt never got acknowledged, so a heartbeat repairs the
// Control row instead of failing on an unknown local id.
func registerUnreportedWorktree(ctx context.Context, runtime *daemonRuntime, worktree state.Worktree) error {
	identity := worktreeid.Identity{
		Toplevel:     worktree.Toplevel,
		GitDir:       worktree.GitDir,
		CommonDir:    worktree.GitDir,
		ToplevelFSID: worktree.ToplevelFSID,
		GitDirFSID:   worktree.GitDirFSID,
		WorktreeID:   worktree.WorktreeID,
	}
	summary, resolved, err := summarizeWorktree(ctx, worktree.Toplevel)
	if err != nil {
		summary = readOnlySummary{}
		resolved = identity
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
		if proposal.State == "pending" {
			projection.PendingMergeProposals++
		}
	}

	cached, err := runtime.store.HarnessBundle(ctx)
	if err != nil {
		return heartbeatProjection{}, err
	}
	if cached == nil {
		return projection, nil
	}
	revisionID, manifest := cached.RevisionID, cached.ManifestSHA256
	projection.BundleRevisionID = &revisionID
	projection.ManifestSHA256 = &manifest

	report, ok, err := localDrift(ctx, runtime)
	if err != nil {
		return heartbeatProjection{}, err
	}
	if ok {
		projection.Drift = driftPayload{
			Missing:         nonNil(report.Missing),
			Modified:        nonNil(report.Modified),
			Untracked:       nonNil(report.Untracked),
			PendingApproval: nonNil(report.PendingApproval),
			MergeRequired:   nonNil(report.MergeRequired),
		}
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
