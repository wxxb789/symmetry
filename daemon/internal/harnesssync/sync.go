package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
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

// Engine projects bundle revisions into one managed root. Every read and every
// mutation runs relative to that root, and every activation path re-checks the
// current exact approval of the sealed artifact it is about to project.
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

func (engine *Engine) managedRoot() (*os.Root, error) {
	return openRoot(engine.ManagedRoot, true)
}

// Plan computes a read-only projection plan. Unsafe paths fail the whole plan;
// unmanaged collisions, shape conflicts, and approval gates become explicit
// blocked actions.
func (engine *Engine) Plan(revision BundleRevision, state ManagedState) (SyncPlan, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return SyncPlan{}, err
	}
	root, err := engine.managedRoot()
	if err != nil {
		return SyncPlan{}, err
	}
	defer root.Close()
	return engine.planRevision(root, sealed, state)
}

func (engine *Engine) planRevision(root *os.Root, revision BundleRevision, state ManagedState) (SyncPlan, error) {
	plan := SyncPlan{
		RevisionID:     revision.ID,
		Revision:       revision.Revision,
		ManifestSHA256: revision.ManifestSHA256,
		GeneratedAt:    engine.now(),
		Actions:        make([]PlanAction, 0, len(revision.Artifacts)),
	}
	resolvedTargets := make(map[string]string, len(revision.Artifacts))
	for _, artifact := range sortedArtifacts(revision.Artifacts) {
		if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
			return SyncPlan{}, err
		}
		if err := reconcileDirectorySwap(root, artifact.TargetPath); err != nil {
			return SyncPlan{}, err
		}
		action, err := engine.planArtifact(root, revision, artifact, state)
		if err != nil {
			return SyncPlan{}, err
		}
		foldedTarget := strings.ToLower(action.TargetPath)
		if prev, dup := resolvedTargets[foldedTarget]; dup {
			return SyncPlan{}, fmt.Errorf("%w: artifacts %q and %q resolve to the same path %s", ErrUnsafePath, prev, artifact.ID, action.TargetPath)
		}
		resolvedTargets[foldedTarget] = artifact.ID
		plan.Actions = append(plan.Actions, action)
	}
	return plan, nil
}

func (engine *Engine) planArtifact(root *os.Root, revision BundleRevision, artifact Artifact, state ManagedState) (PlanAction, error) {
	action := PlanAction{
		ArtifactID:    artifact.ID,
		Kind:          artifact.Kind,
		Scope:         artifact.Scope,
		ContentSHA256: artifact.ContentSHA256,
	}
	targetAbsolute, isDirectory, err := artifactTarget(engine.ManagedRoot, artifact)
	if err != nil {
		return PlanAction{}, err
	}
	action.TargetPath = targetAbsolute
	if artifact.Executable() && !engine.approved(artifact) {
		action.Action = ActionPendingApproval
		action.Reason = "executable harness artifact requires an exact (artifact_id, content_sha256) approval"
		return action, nil
	}
	if artifact.MixedConfig {
		return engine.planMixedConfig(root, revision, artifact, action)
	}
	return engine.planOwnedArtifact(root, artifact, isDirectory, action, state, provenanceFor(revision, artifact, engine.now()))
}

func (engine *Engine) planMixedConfig(root *os.Root, revision BundleRevision, artifact Artifact, action PlanAction) (PlanAction, error) {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return PlanAction{}, err
	}
	info, err := root.Lstat(artifact.TargetPath)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return PlanAction{}, err
	}
	var current []byte
	if exists {
		if info.Mode()&fs.ModeSymlink != 0 {
			return PlanAction{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if !info.Mode().IsRegular() {
			action.Action = ActionConflict
			action.Reason = "mixed config target is not a regular file"
			return action, nil
		}
		if current, err = root.ReadFile(artifact.TargetPath); err != nil {
			return PlanAction{}, err
		}
	}
	proposal, err := buildMergeProposal(revision, artifact, current, engine.now())
	if errors.Is(err, ErrShapeConflict) {
		action.Action = ActionConflict
		action.Reason = "managed key would replace an unmanaged user value"
		return action, nil
	}
	if err != nil {
		return PlanAction{}, err
	}
	// Classify the effective merged JSON configuration, not only the desired
	// fragment, so a mixed config that activates an MCP server, hook, or local
	// command through the merged result cannot bypass executable approval.
	if (artifact.Executable() || effectiveConfigCanExecute(proposal.merged)) && !engine.approved(artifact) {
		action.Action = ActionPendingApproval
		action.Reason = "executable mixed config requires an exact (artifact_id, content_sha256) approval"
		return action, nil
	}
	action.Merge = &proposal
	if bytes.Equal(current, proposal.merged) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionMergeRequired
	action.Reason = "mixed user+team config requires explicit user-applied merge"
	return action, nil
}

func (engine *Engine) planOwnedArtifact(root *os.Root, artifact Artifact, isDirectory bool, action PlanAction, state ManagedState, expected ProvenanceEntry) (PlanAction, error) {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return PlanAction{}, err
	}
	info, err := root.Lstat(artifact.TargetPath)
	if errors.Is(err, fs.ErrNotExist) {
		action.Action = ActionInstall
		return action, nil
	}
	if err != nil {
		return PlanAction{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return PlanAction{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
	}
	if isDirectory {
		return engine.planOwnedDirectory(root, artifact, info, action, expected)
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
	content, err := root.ReadFile(artifact.TargetPath)
	if err != nil {
		return PlanAction{}, err
	}
	if sha256Hex(content) == sha256Hex(artifact.Files[0].Content) && modeEquivalent(artifact.Files[0].Mode, info.Mode()) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionUpdate
	return action, nil
}

func (engine *Engine) planOwnedDirectory(root *os.Root, artifact Artifact, info fs.FileInfo, action PlanAction, expected ProvenanceEntry) (PlanAction, error) {
	if !info.IsDir() {
		action.Action = ActionConflict
		action.Reason = "unmanaged file occupies a managed directory path"
		return action, nil
	}
	receipt, ok, err := readProvenanceReceipt(root, artifact.TargetPath)
	if err != nil {
		return PlanAction{}, err
	}
	if !ok || receipt.ArtifactID != artifact.ID {
		action.Action = ActionConflict
		action.Reason = "unmanaged path collision"
		return action, nil
	}
	diskDigest, err := directoryContentDigest(root, artifact.TargetPath)
	if err != nil {
		return PlanAction{}, err
	}
	// A no-op still has to name the delivering revision, so a receipt left by
	// an earlier revision is republished rather than treated as current.
	if diskDigest == expectedDirectoryDigest(artifact.Files) && receiptMatches(receipt, expected) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionUpdate
	return action, nil
}

// receiptMatches compares the identity a receipt must carry to name the
// revision that delivered the current projection. Only the receive timestamp is
// allowed to differ.
func receiptMatches(receipt, expected ProvenanceEntry) bool {
	return receipt.ArtifactID == expected.ArtifactID &&
		receipt.Kind == expected.Kind &&
		receipt.Scope == expected.Scope &&
		receipt.BundleRevisionID == expected.BundleRevisionID &&
		receipt.BundleRevision == expected.BundleRevision &&
		receipt.ManifestSHA256 == expected.ManifestSHA256 &&
		receipt.ContentSHA256 == expected.ContentSHA256 &&
		receipt.TargetPath == expected.TargetPath
}

// Apply re-derives the plan from the sealed revision and the current on-disk
// state, refuses any supplied plan that does not match it, and writes only
// owned artifacts. Mixed-config bodies are never written here.
func (engine *Engine) Apply(revision BundleRevision, plan SyncPlan, state ManagedState) (ApplyResult, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return ApplyResult{}, err
	}
	if plan.ManifestSHA256 != sealed.ManifestSHA256 {
		return ApplyResult{}, fmt.Errorf("%w: plan manifest %q does not match revision %q", ErrBundleIntegrity, plan.ManifestSHA256, sealed.ManifestSHA256)
	}
	if plan.RevisionID != sealed.ID || plan.Revision != sealed.Revision {
		return ApplyResult{}, fmt.Errorf("%w: plan revision (%q, v%d) does not match (%q, v%d)", ErrStalePlan, plan.RevisionID, plan.Revision, sealed.ID, sealed.Revision)
	}
	root, err := engine.managedRoot()
	if err != nil {
		return ApplyResult{}, err
	}
	defer root.Close()
	derived, err := engine.planRevision(root, sealed, state)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := comparePlans(plan, derived); err != nil {
		return ApplyResult{}, err
	}
	byID := make(map[string]Artifact, len(sealed.Artifacts))
	for _, artifact := range sealed.Artifacts {
		byID[artifact.ID] = artifact
	}
	result := ApplyResult{State: state.Clone()}
	for _, action := range derived.Actions {
		artifact := byID[action.ArtifactID]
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
			result.State.setEntry(provenanceFor(sealed, artifact, engine.now()))
			if action.Merge != nil {
				result.State.setManagedValues(action.Merge.TargetPath, action.Merge.ManagedValues)
				result.State.setCredentialReferences(action.Merge.TargetPath, action.Merge.CredentialReferences)
			}
			result.Applied = append(result.Applied, applied)
			continue
		case ActionInstall, ActionUpdate:
			if artifact.MixedConfig {
				return ApplyResult{}, fmt.Errorf("harnesssync: artifact %q is a mixed config; use ApplyMerge", artifact.ID)
			}
			entry := provenanceFor(sealed, artifact, engine.now())
			if err := engine.writeArtifact(root, artifact, entry, action.Action == ActionInstall, state); err != nil {
				return ApplyResult{}, err
			}
			result.State.setEntry(entry)
			result.Applied = append(result.Applied, applied)
			continue
		default:
			return ApplyResult{}, fmt.Errorf("harnesssync: unsupported plan action %q", action.Action)
		}
	}
	return result, nil
}

func (engine *Engine) writeArtifact(root *os.Root, artifact Artifact, entry ProvenanceEntry, install bool, state ManagedState) error {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return err
	}
	if artifact.Kind == ArtifactSkill || len(artifact.Files) > 1 {
		return writeArtifactDirectory(root, artifact, entry, install)
	}
	info, err := root.Lstat(artifact.TargetPath)
	if err == nil {
		if install {
			return ErrUnmanagedCollision
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if info.IsDir() {
			return ErrUnmanagedCollision
		}
		prev, ok := state.Entries[artifact.TargetPath]
		if !ok || prev.ArtifactID != artifact.ID {
			return ErrUnmanagedCollision
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeFileAtomically(root, artifact.TargetPath, artifact.Files[0].Content, artifact.Files[0].Mode, install)
}

func comparePlans(supplied, derived SyncPlan) error {
	if supplied.ManifestSHA256 != derived.ManifestSHA256 ||
		supplied.RevisionID != derived.RevisionID ||
		supplied.Revision != derived.Revision ||
		len(supplied.Actions) != len(derived.Actions) {
		return ErrStalePlan
	}
	for index, action := range supplied.Actions {
		current := derived.Actions[index]
		if action.ArtifactID != current.ArtifactID ||
			action.Action != current.Action ||
			action.ContentSHA256 != current.ContentSHA256 ||
			action.Kind != current.Kind ||
			action.TargetPath != current.TargetPath {
			return fmt.Errorf("%w: artifact %q", ErrStalePlan, action.ArtifactID)
		}
	}
	return nil
}

func sealedRevision(revision BundleRevision) (BundleRevision, error) {
	sealed := cloneRevision(revision)
	if err := SealBundle(&sealed); err != nil {
		return BundleRevision{}, err
	}
	return sealed, nil
}

func provenanceFor(revision BundleRevision, artifact Artifact, receivedAt time.Time) ProvenanceEntry {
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

func writeArtifactDirectory(root *os.Root, artifact Artifact, entry ProvenanceEntry, install bool) error {
	if err := reconcileDirectorySwap(root, artifact.TargetPath); err != nil {
		return err
	}
	if info, err := root.Lstat(artifact.TargetPath); err == nil {
		if install {
			return ErrUnmanagedCollision
		}
		if !info.IsDir() {
			return ErrUnmanagedCollision
		}
		receipt, ok, err := readProvenanceReceipt(root, artifact.TargetPath)
		if err != nil {
			return err
		}
		if !ok || receipt.ArtifactID != artifact.ID {
			return ErrUnmanagedCollision
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if parent := path.Dir(artifact.TargetPath); parent != "." {
		if err := ensureNoSymlinkParent(root, parent); err != nil {
			return err
		}
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	temporary, err := newTempDir(root, path.Dir(artifact.TargetPath), ".symmetry-stage-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.RemoveAll(temporary)
		}
	}()
	if err := writeArtifactFiles(root, temporary, artifact.Files); err != nil {
		return err
	}
	receipt, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileInRoot(root, path.Join(temporary, provenanceFileName), append(receipt, '\n'), 0o644); err != nil {
		return err
	}
	if err := publishDirectory(root, artifact.TargetPath, temporary, install); err != nil {
		return err
	}
	cleanup = false
	return nil
}

type directorySwapReceipt struct {
	Target string `json:"target"`
	Backup string `json:"backup"`
	Staged string `json:"staged"`
}

func swapReceiptPath(target string) string {
	parent := path.Dir(target)
	base := path.Base(target)
	return path.Join(parent, ".symmetry-swap-"+base+".json")
}

func swapBackupPath(target string) string {
	parent := path.Dir(target)
	base := path.Base(target)
	return path.Join(parent, ".symmetry-backup-"+base)
}

// reconcileDirectorySwap completes or rolls back a previously interrupted
// directory swap using the deterministic swap receipt inside the managed root.
func reconcileDirectorySwap(root *os.Root, target string) error {
	receiptPath := swapReceiptPath(target)
	info, err := root.Lstat(receiptPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%w: swap receipt %s is a symlink", ErrUnsafePath, receiptPath)
	}
	raw, err := root.ReadFile(receiptPath)
	if err != nil {
		return err
	}
	var receipt directorySwapReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return fmt.Errorf("%w: corrupt swap receipt %s: %v", ErrBundleIntegrity, receiptPath, err)
	}
	if receipt.Target != target || receipt.Backup == "" {
		return fmt.Errorf("%w: invalid swap receipt %s", ErrBundleIntegrity, receiptPath)
	}
	_, targetErr := root.Lstat(target)
	targetExists := targetErr == nil
	if targetErr != nil && !errors.Is(targetErr, fs.ErrNotExist) {
		return targetErr
	}
	_, backupErr := root.Lstat(receipt.Backup)
	backupExists := backupErr == nil
	if backupErr != nil && !errors.Is(backupErr, fs.ErrNotExist) {
		return backupErr
	}
	// If crash occurred after moving live target to backup and before moving
	// staged tree into target, restore the previous valid projection.
	if !targetExists && backupExists {
		if err := root.Rename(receipt.Backup, target); err != nil {
			return fmt.Errorf("harnesssync: restore interrupted directory swap %s: %w", target, err)
		}
		backupExists = false
	}
	if backupExists {
		_ = root.RemoveAll(receipt.Backup)
	}
	if receipt.Staged != "" && receipt.Staged != target {
		_ = root.RemoveAll(receipt.Staged)
	}
	return root.Remove(receiptPath)
}

// publishDirectory keeps the previous owned tree via a deterministic swap
// receipt and backup path inside the root so crash interruption before or
// after the first rename is deterministically recoverable on next entry.
func publishDirectory(root *os.Root, target, temporary string, install bool) error {
	if err := reconcileDirectorySwap(root, target); err != nil {
		return err
	}
	if install {
		// Install must never overwrite an existing target.
		if _, err := root.Lstat(target); err == nil {
			return ErrUnmanagedCollision
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return root.Rename(temporary, target)
	}
	return publishDirectoryWithHook(root, target, temporary, nil)
}

// publishDirectoryWithHook allows tests to simulate a daemon exit at either
// rename boundary ("before_first_rename" or "after_first_rename").
func publishDirectoryWithHook(root *os.Root, target, temporary string, crashAt func(stage string) error) error {
	receiptPath := swapReceiptPath(target)
	backupPath := swapBackupPath(target)
	hadTarget := false
	if _, err := root.Lstat(target); err == nil {
		hadTarget = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if hadTarget {
		receiptBytes, err := json.Marshal(directorySwapReceipt{
			Target: target,
			Backup: backupPath,
			Staged: temporary,
		})
		if err != nil {
			return err
		}
		if err := writeFileInRoot(root, receiptPath, receiptBytes, 0o600); err != nil {
			return err
		}
		if crashAt != nil {
			if err := crashAt("before_first_rename"); err != nil {
				return err
			}
		}
		if err := root.Rename(target, backupPath); err != nil {
			_ = root.Remove(receiptPath)
			return err
		}
		if crashAt != nil {
			if err := crashAt("after_first_rename"); err != nil {
				return err
			}
		}
	}
	if err := root.Rename(temporary, target); err != nil {
		if hadTarget {
			if restoreErr := root.Rename(backupPath, target); restoreErr != nil {
				return fmt.Errorf("harnesssync: publish %s failed (%v) and restore failed (%w)", target, err, restoreErr)
			}
			_ = root.Remove(receiptPath)
		}
		return err
	}
	if hadTarget {
		_ = root.RemoveAll(backupPath)
		_ = root.Remove(receiptPath)
	}
	return nil
}

func writeArtifactFiles(root *os.Root, base string, files []ArtifactFile) error {
	if err := root.MkdirAll(base, 0o700); err != nil {
		return err
	}
	for _, file := range files {
		destination := path.Join(base, file.Path)
		if parent := path.Dir(destination); parent != base {
			if err := root.MkdirAll(parent, 0o700); err != nil {
				return err
			}
		}
		if err := writeFileInRoot(root, destination, file.Content, file.Mode); err != nil {
			return err
		}
	}
	return nil
}

func writeFileInRoot(root *os.Root, destination string, content []byte, mode fs.FileMode) error {
	file, err := root.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return root.Chmod(destination, mode)
}

func writeFileAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, createExclusive bool) error {
	parent := path.Dir(relative)
	if parent != "." {
		if err := ensureNoSymlinkParent(root, parent); err != nil {
			return err
		}
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	if createExclusive {
		file, err := root.OpenFile(relative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				return ErrUnmanagedCollision
			}
			return err
		}
		if _, err := file.Write(content); err != nil {
			_ = file.Close()
			_ = root.Remove(relative)
			return err
		}
		if err := file.Close(); err != nil {
			_ = root.Remove(relative)
			return err
		}
		return root.Chmod(relative, mode)
	}
	temporary := path.Join(parent, ".symmetry-"+randomSuffix()+".tmp")
	if err := writeFileInRoot(root, temporary, content, mode); err != nil {
		return err
	}
	if err := root.Rename(temporary, relative); err != nil {
		_ = root.Remove(temporary)
		return err
	}
	return nil
}

func readProvenanceReceipt(root *os.Root, directory string) (ProvenanceEntry, bool, error) {
	relative := path.Join(directory, provenanceFileName)
	info, err := root.Lstat(relative)
	if errors.Is(err, fs.ErrNotExist) {
		return ProvenanceEntry{}, false, nil
	}
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return ProvenanceEntry{}, false, fmt.Errorf("%w: provenance receipt is a symlink", ErrUnsafePath)
	}
	content, err := root.ReadFile(relative)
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

func directoryContentDigest(root *os.Root, directory string) (string, error) {
	type entry struct {
		name string
		mode fs.FileMode
	}
	var entries []entry
	err := walkTree(root, directory, func(name string, info fs.FileInfo) error {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: managed directory contains symlink %s", ErrUnsafePath, name)
		}
		if info.IsDir() || name == provenanceFileName {
			return nil
		}
		entries = append(entries, entry{name: name, mode: info.Mode()})
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	digest := newContentDigest()
	for _, item := range entries {
		content, err := root.ReadFile(path.Join(directory, item.name))
		if err != nil {
			return "", err
		}
		digest.add(item.name, item.mode, content)
	}
	return digest.finish(), nil
}

func expectedDirectoryDigest(files []ArtifactFile) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b ArtifactFile) int { return strings.Compare(a.Path, b.Path) })
	digest := newContentDigest()
	for _, file := range sorted {
		digest.add(file.Path, file.Mode, file.Content)
	}
	return digest.finish()
}
