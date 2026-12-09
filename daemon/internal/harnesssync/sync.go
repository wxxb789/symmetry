package harnesssync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ActionKind is one sync decision.
type ActionKind string

const (
	ActionInstall         ActionKind = "install"
	ActionUpdate          ActionKind = "update"
	ActionNoop            ActionKind = "noop"
	ActionMerged          ActionKind = "merged"
	ActionPendingApproval ActionKind = "pending_approval"
	ActionMergeRequired   ActionKind = "merge_required"
	ActionConflict        ActionKind = "conflict"
)

// PlanAction is one deterministic per-artifact decision.
type PlanAction struct {
	ArtifactID    string
	Kind          ArtifactKind
	Scope         string
	Action        ActionKind
	TargetPath    string
	ContentSHA256 string
	Reason        string
	Merge         *MergeProposal
}

// SyncPlan is the ordered plan for one bundle revision.
type SyncPlan struct {
	RevisionID     string
	Revision       int64
	ManifestSHA256 string
	GeneratedAt    time.Time
	Actions        []PlanAction
}

// Blocked reports whether any action needs approval, a merge, or conflict
// resolution before projection is complete.
func (plan SyncPlan) Blocked() bool {
	for _, action := range plan.Actions {
		switch action.Action {
		case ActionPendingApproval, ActionMergeRequired, ActionConflict:
			return true
		}
	}
	return false
}

// AppliedAction records one applied or explicitly skipped decision.
type AppliedAction struct {
	ArtifactID    string
	Action        ActionKind
	TargetPath    string
	ContentSHA256 string
	Reason        string
}

// ApplyResult is the durable state after applying a plan.
type ApplyResult struct {
	Applied []AppliedAction
	Skipped []AppliedAction
	State   ManagedState
}

// Engine projects bundle revisions into one managed root.
type Engine struct {
	ManagedRoot string
	BundleRoot  string
	Approvals   []ExecutableApprovalRecord
	Now         func() time.Time
}

func (engine *Engine) now() time.Time {
	if engine.Now != nil {
		return engine.Now()
	}
	return time.Now().UTC()
}

func (engine *Engine) approved(artifact Artifact) bool {
	for _, record := range engine.Approvals {
		if record.ArtifactID == artifact.ID && record.ContentSHA256 == artifact.ContentSHA256 {
			return true
		}
	}
	return false
}

// Plan computes a read-only projection plan. Unsafe paths fail the whole plan;
// unmanaged collisions and approval gates become explicit blocked actions.
func (engine *Engine) Plan(revision BundleRevision, state ManagedState) (SyncPlan, error) {
	if strings.TrimSpace(engine.ManagedRoot) == "" {
		return SyncPlan{}, errors.New("harnesssync: engine has no managed root")
	}
	if err := SealBundle(&revision); err != nil {
		return SyncPlan{}, err
	}
	plan := SyncPlan{
		RevisionID:     revision.ID,
		Revision:       revision.Revision,
		ManifestSHA256: revision.ManifestSHA256,
		GeneratedAt:    engine.now(),
		Actions:        make([]PlanAction, 0, len(revision.Artifacts)),
	}
	for _, artifact := range sortedArtifacts(revision) {
		action := PlanAction{
			ArtifactID:    artifact.ID,
			Kind:          artifact.Kind,
			Scope:         artifact.Scope,
			ContentSHA256: artifact.ContentSHA256,
		}
		if artifact.Executable() && !engine.approved(artifact) {
			action.Action = ActionPendingApproval
			action.Reason = "executable harness artifact requires an exact (artifact_id, content_sha256) approval"
			plan.Actions = append(plan.Actions, action)
			continue
		}
		targetAbsolute, isDirectory, err := artifactTarget(engine.ManagedRoot, artifact)
		if err != nil {
			return SyncPlan{}, err
		}
		action.TargetPath = targetAbsolute
		if artifact.MixedConfig {
			decided, planErr := engine.planMixedConfig(revision, artifact, targetAbsolute, action)
			if planErr != nil {
				return SyncPlan{}, planErr
			}
			plan.Actions = append(plan.Actions, decided)
			continue
		}
		decided, err := engine.planOwnedArtifact(artifact, targetAbsolute, isDirectory, action, state)
		if err != nil {
			return SyncPlan{}, err
		}
		plan.Actions = append(plan.Actions, decided)
	}
	return plan, nil
}

func (engine *Engine) planMixedConfig(revision BundleRevision, artifact Artifact, targetAbsolute string, action PlanAction) (PlanAction, error) {
	info, err := os.Lstat(targetAbsolute)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return PlanAction{}, err
	}
	if exists && !info.Mode().IsRegular() {
		action.Action = ActionConflict
		action.Reason = "mixed config target is not a regular file"
		return action, nil
	}
	var current []byte
	if exists {
		current, err = os.ReadFile(targetAbsolute)
		if err != nil {
			return PlanAction{}, err
		}
	}
	proposal, err := buildMergeProposal(revision, artifact, current, engine.now())
	if err != nil {
		return PlanAction{}, err
	}
	action.Merge = &proposal
	if proposal.UnifiedDiff == "" {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionMergeRequired
	action.Reason = "mixed user+team config requires explicit user-applied merge"
	return action, nil
}

func (engine *Engine) planOwnedArtifact(artifact Artifact, targetAbsolute string, isDirectory bool, action PlanAction, state ManagedState) (PlanAction, error) {
	info, err := os.Lstat(targetAbsolute)
	if os.IsNotExist(err) {
		action.Action = ActionInstall
		return action, nil
	}
	if err != nil {
		return PlanAction{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return PlanAction{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, targetAbsolute)
	}
	if isDirectory {
		return engine.planOwnedDirectory(artifact, targetAbsolute, info, action)
	}
	if info.IsDir() {
		action.Action = ActionConflict
		action.Reason = "unmanaged directory occupies a managed file path"
		return action, nil
	}
	entry, ok := state.Entries[artifact.TargetPath]
	if !ok || entry.ArtifactID != artifact.ID {
		action.Action = ActionConflict
		action.Reason = "unmanaged path collision"
		return action, nil
	}
	content, err := os.ReadFile(targetAbsolute)
	if err != nil {
		return PlanAction{}, err
	}
	if sha256Hex(content) == sha256Hex(artifact.Files[0].Content) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionUpdate
	return action, nil
}

func (engine *Engine) planOwnedDirectory(artifact Artifact, targetAbsolute string, info fs.FileInfo, action PlanAction) (PlanAction, error) {
	if !info.IsDir() {
		action.Action = ActionConflict
		action.Reason = "unmanaged file occupies a managed directory path"
		return action, nil
	}
	receipt, ok, err := readProvenanceReceipt(targetAbsolute)
	if err != nil {
		return PlanAction{}, err
	}
	if !ok || receipt.ArtifactID != artifact.ID {
		action.Action = ActionConflict
		action.Reason = "unmanaged path collision"
		return action, nil
	}
	diskDigest, err := directoryContentDigest(targetAbsolute)
	if err != nil {
		return PlanAction{}, err
	}
	if diskDigest == expectedDirectoryDigest(artifact.Files) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionUpdate
	return action, nil
}

// Apply writes only plan actions that passed the safety gates. Mixed config
// actions are never written here; use ApplyMerge after user confirmation.
func (engine *Engine) Apply(revision BundleRevision, plan SyncPlan, state ManagedState) (ApplyResult, error) {
	if err := SealBundle(&revision); err != nil {
		return ApplyResult{}, err
	}
	if plan.ManifestSHA256 != revision.ManifestSHA256 {
		return ApplyResult{}, fmt.Errorf("%w: plan manifest %q does not match revision %q", ErrBundleIntegrity, plan.ManifestSHA256, revision.ManifestSHA256)
	}
	byID := make(map[string]Artifact, len(revision.Artifacts))
	for _, artifact := range revision.Artifacts {
		byID[artifact.ID] = artifact
	}
	result := ApplyResult{State: state.Clone()}
	for _, action := range plan.Actions {
		artifact, ok := byID[action.ArtifactID]
		if !ok {
			return ApplyResult{}, fmt.Errorf("harnesssync: plan action references unknown artifact %q", action.ArtifactID)
		}
		applied := AppliedAction{
			ArtifactID:    action.ArtifactID,
			Action:        action.Action,
			TargetPath:    action.TargetPath,
			ContentSHA256: action.ContentSHA256,
			Reason:        action.Reason,
		}
		switch action.Action {
		case ActionPendingApproval, ActionMergeRequired, ActionConflict:
			result.Skipped = append(result.Skipped, applied)
			continue
		case ActionNoop:
			entry := provenanceFor(revision, artifact, action.TargetPath, engine.now())
			result.State.setEntry(entry)
			if action.Merge != nil {
				result.State.setManagedValues(action.Merge.TargetPath, action.Merge.ManagedValues)
				result.State.setCredentialReferences(action.Merge.TargetPath, action.Merge.CredentialReferences)
			}
			result.Applied = append(result.Applied, applied)
			continue
		case ActionInstall, ActionUpdate:
			targetAbsolute, isDirectory, err := artifactTarget(engine.ManagedRoot, artifact)
			if err != nil {
				return ApplyResult{}, err
			}
			entry := provenanceFor(revision, artifact, targetAbsolute, engine.now())
			if isDirectory {
				if err := writeArtifactDirectory(artifact, targetAbsolute, entry); err != nil {
					return ApplyResult{}, err
				}
			} else {
				if err := writeArtifactFile(artifact, targetAbsolute, state); err != nil {
					return ApplyResult{}, err
				}
			}
			result.State.setEntry(entry)
			applied.TargetPath = targetAbsolute
			result.Applied = append(result.Applied, applied)
			continue
		default:
			return ApplyResult{}, fmt.Errorf("harnesssync: unsupported plan action %q", action.Action)
		}
	}
	return result, nil
}

func provenanceFor(revision BundleRevision, artifact Artifact, target string, receivedAt time.Time) ProvenanceEntry {
	return ProvenanceEntry{
		ArtifactID:       artifact.ID,
		Kind:             artifact.Kind,
		Scope:            artifact.Scope,
		BundleRevisionID: revision.ID,
		BundleRevision:   revision.Revision,
		ManifestSHA256:   revision.ManifestSHA256,
		ContentSHA256:    artifact.ContentSHA256,
		TargetPath:       artifact.TargetPath,
		ReceivedAt:       receivedAt,
	}
}

func writeArtifactDirectory(artifact Artifact, target string, entry ProvenanceEntry) error {
	info, err := os.Lstat(target)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if exists {
		if !info.IsDir() {
			return ErrUnmanagedCollision
		}
		receipt, ok, err := readProvenanceReceipt(target)
		if err != nil {
			return err
		}
		if !ok || receipt.ArtifactID != artifact.ID {
			return ErrUnmanagedCollision
		}
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(parent, ".symmetry-stage-")
	if err != nil {
		return err
	}
	cleanup := temporary
	defer func() {
		if cleanup != "" {
			_ = os.RemoveAll(cleanup)
		}
	}()
	for _, file := range artifact.Files {
		destination, err := filePathWithin(temporary, file.Path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		mode := file.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(destination, file.Content, mode); err != nil {
			return err
		}
		if err := os.Chmod(destination, mode); err != nil {
			return err
		}
	}
	receiptBytes, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(temporary, provenanceFileName), append(receiptBytes, '\n'), 0o644); err != nil {
		return err
	}
	if exists {
		if err := os.RemoveAll(target); err != nil {
			return err
		}
	}
	if err := os.Rename(temporary, target); err != nil {
		return err
	}
	cleanup = ""
	return nil
}

func writeArtifactFile(artifact Artifact, target string, state ManagedState) error {
	info, err := os.Lstat(target)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if exists {
		if info.IsDir() {
			return ErrUnmanagedCollision
		}
		entry, ok := state.Entries[artifact.TargetPath]
		if !ok || entry.ArtifactID != artifact.ID {
			return ErrUnmanagedCollision
		}
	}
	mode := artifact.Files[0].Mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	return writeFileAtomically(target, artifact.Files[0].Content, mode)
}

func writeFileAtomically(target string, content []byte, mode fs.FileMode) error {
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(parent, ".symmetry-*.tmp")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer func() {
		_ = os.Remove(name)
	}()
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Chmod(mode); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(name, target)
}

func readProvenanceReceipt(directory string) (ProvenanceEntry, bool, error) {
	path := filepath.Join(directory, provenanceFileName)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return ProvenanceEntry{}, false, nil
	}
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ProvenanceEntry{}, false, fmt.Errorf("%w: provenance receipt is a symlink", ErrUnsafePath)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	var entry ProvenanceEntry
	if err := json.Unmarshal(content, &entry); err != nil {
		return ProvenanceEntry{}, false, nil
	}
	if entry.ArtifactID == "" {
		return ProvenanceEntry{}, false, nil
	}
	return entry, true, nil
}

func directoryContentDigest(root string) (string, error) {
	var relativePaths []string
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: managed directory contains symlink %s", ErrUnsafePath, current)
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == provenanceFileName {
			return nil
		}
		relativePaths = append(relativePaths, relative)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(relativePaths)
	digest := newContentDigest()
	for _, relative := range relativePaths {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative)))
		if err != nil {
			return "", err
		}
		digest.add(relative, content)
	}
	return digest.finish(), nil
}

func expectedDirectoryDigest(files []ArtifactFile) string {
	sorted := append([]ArtifactFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	digest := newContentDigest()
	for _, file := range sorted {
		digest.add(file.Path, file.Content)
	}
	return digest.finish()
}

func readOptionalFile(path string) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%w: refusing symlink %s", ErrUnsafePath, path)
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("%w: %s is a directory", ErrUnsafePath, path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}
