package harnesssync

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// PreviewMergeResult derives the exact expected post-image SHA-256 and
// resulting ManagedState for one mixed-config proposal against the current
// confined file without modifying disk. Callers journal ExpectedContentSHA256
// BEFORE calling ApplyMerge so crash recovery can distinguish base, expected,
// and unrelated concurrent edits.
func (engine *Engine) PreviewMergeResult(revision BundleRevision, proposal MergeProposal, state ManagedState) (string, ManagedState, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return "", ManagedState{}, err
	}
	var artifact Artifact
	found := false
	for _, candidate := range sealed.Artifacts {
		if candidate.ID == proposal.ArtifactID {
			artifact, found = candidate, true
			break
		}
	}
	if !found || !artifact.MixedConfig {
		return "", ManagedState{}, fmt.Errorf("%w: no mixed artifact %q", ErrStaleMergeProposal, proposal.ArtifactID)
	}
	if proposal.BundleRevisionID != sealed.ID ||
		proposal.BundleRevision != sealed.Revision ||
		proposal.ManifestSHA256 != sealed.ManifestSHA256 ||
		proposal.ContentSHA256 != artifact.ContentSHA256 ||
		proposal.TargetPath != artifact.TargetPath {
		return "", ManagedState{}, fmt.Errorf("%w: artifact %q changed", ErrStaleMergeProposal, artifact.ID)
	}
	if artifact.Executable() && !engine.approved(artifact) {
		return "", ManagedState{}, fmt.Errorf("%w: artifact %q", ErrApprovalRequired, artifact.ID)
	}
	root, err := engine.managedRoot()
	if err != nil {
		return "", ManagedState{}, err
	}
	defer root.Close()
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return "", ManagedState{}, err
	}
	info, statErr := root.Lstat(artifact.TargetPath)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return "", ManagedState{}, statErr
	}
	var current []byte
	if exists {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", ManagedState{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if !info.Mode().IsRegular() {
			return "", ManagedState{}, ErrUnmanagedCollision
		}
		if current, err = root.ReadFile(artifact.TargetPath); err != nil {
			return "", ManagedState{}, err
		}
	}
	if sha256Hex(current) != proposal.BaseContentSHA256 {
		return "", ManagedState{}, ErrStaleMergeProposal
	}
	derived, err := buildMergeProposal(sealed, artifact, current, engine.now())
	if err != nil {
		return "", ManagedState{}, err
	}
	if effectiveConfigCanExecute(derived.merged) && !engine.approved(artifact) {
		return "", ManagedState{}, fmt.Errorf("%w: artifact %q", ErrApprovalRequired, artifact.ID)
	}
	if derived.UnifiedDiff != proposal.UnifiedDiff || !bytes.Equal(derived.ManagedPatch, proposal.ManagedPatch) {
		return "", ManagedState{}, fmt.Errorf("%w: proposal does not match the sealed artifact", ErrStaleMergeProposal)
	}
	nextState := state.Clone()
	nextState.setEntry(provenanceFor(sealed, artifact, engine.now()))
	nextState.setManagedValues(derived.TargetPath, derived.ManagedValues)
	nextState.setCredentialReferences(derived.TargetPath, derived.CredentialReferences)
	return sha256Hex(derived.merged), nextState, nil
}

// RecoverMergedManagedState rebuilds the ManagedState update for an already
// written mixed-config file whose post-image digest matches expectedSHA.
func (engine *Engine) RecoverMergedManagedState(revision BundleRevision, proposal MergeProposal, state ManagedState, expectedSHA string) (ManagedState, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return ManagedState{}, err
	}
	var artifact Artifact
	found := false
	for _, candidate := range sealed.Artifacts {
		if candidate.ID == proposal.ArtifactID {
			artifact, found = candidate, true
			break
		}
	}
	if !found || !artifact.MixedConfig {
		return ManagedState{}, fmt.Errorf("%w: no mixed artifact %q", ErrStaleMergeProposal, proposal.ArtifactID)
	}
	if proposal.BundleRevisionID != sealed.ID ||
		(proposal.BundleRevision > 0 && proposal.BundleRevision != sealed.Revision) ||
		proposal.ManifestSHA256 != sealed.ManifestSHA256 ||
		proposal.ContentSHA256 != artifact.ContentSHA256 ||
		proposal.TargetPath != artifact.TargetPath {
		return ManagedState{}, fmt.Errorf("%w: recovery revision/artifact identity mismatch for %q",
			ErrStaleMergeProposal, artifact.ID)
	}
	currentSHA, current, err := engine.readManagedFile(artifact.TargetPath)
	if err != nil {
		return ManagedState{}, err
	}
	if expectedSHA == "" || currentSHA != expectedSHA {
		return ManagedState{}, ErrStaleMergeProposal
	}
	derived, err := buildMergeProposal(sealed, artifact, current, engine.now())
	if err != nil {
		return ManagedState{}, err
	}
	nextState := state.Clone()
	nextState.setEntry(provenanceFor(sealed, artifact, engine.now()))
	nextState.setManagedValues(derived.TargetPath, derived.ManagedValues)
	nextState.setCredentialReferences(derived.TargetPath, derived.CredentialReferences)
	return nextState, nil
}

// ReadManagedFileSHA256 reads targetPath through the engine's confined
// no-symlink managed root and returns its SHA-256 hex digest.
func (engine *Engine) ReadManagedFileSHA256(targetPath string) (string, error) {
	digest, _, err := engine.readManagedFile(targetPath)
	return digest, err
}

func (engine *Engine) readManagedFile(targetPath string) (string, []byte, error) {
	root, err := engine.managedRoot()
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	if err := ensureNoSymlinkParent(root, targetPath); err != nil {
		return "", nil, err
	}
	info, err := root.Lstat(targetPath)
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, targetPath)
	}
	if !info.Mode().IsRegular() {
		return "", nil, ErrUnmanagedCollision
	}
	data, err := root.ReadFile(targetPath)
	if err != nil {
		return "", nil, err
	}
	return sha256Hex(data), data, nil
}
