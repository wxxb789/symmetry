package collector

import (
	"context"
	"strings"
)

// ManagedWorktreeProvider dynamically supplies live Symmetry-managed worktree
// bindings (for example from state.Store's managed_launches table) so a
// long-lived collector immediately recognizes runs launched after startup
// without requiring a daemon restart.
type ManagedWorktreeProvider func(ctx context.Context) ([]ManagedWorktree, error)

// SetManagedProvider installs a dynamic managed worktree lookup hook on an
// EnrolledAuthority. Static managed entries configured at startup remain
// authoritative; dynamic entries returned by provider are verified live
// against their enrolled repository, worktree root pin, and launch-time
// PhysicalIdentity on each lookup.
func (a *EnrolledAuthority) SetManagedProvider(provider ManagedWorktreeProvider) {
	a.managedMu.Lock()
	defer a.managedMu.Unlock()
	a.managedProvider = provider
}

func (a *EnrolledAuthority) effectiveManaged(ctx context.Context) ([]ManagedWorktree, error) {
	a.managedMu.RLock()
	provider := a.managedProvider
	staticManaged := a.managed
	a.managedMu.RUnlock()
	if provider == nil {
		return staticManaged, nil
	}
	dynamic, err := provider(ctx)
	if err != nil {
		return nil, err
	}
	if len(dynamic) == 0 {
		return staticManaged, nil
	}
	type key struct {
		harness string
		session string
		runID   string
	}
	seen := make(map[key]struct{}, len(staticManaged)+len(dynamic))
	out := make([]ManagedWorktree, 0, len(staticManaged)+len(dynamic))
	for _, m := range staticManaged {
		k := key{harness: m.HarnessKind, session: m.NativeSessionID, runID: m.RunID}
		seen[k] = struct{}{}
		out = append(out, m)
	}
	for _, worktree := range dynamic {
		runID := strings.TrimSpace(worktree.RunID)
		slug := strings.TrimSpace(worktree.RepositorySlug)
		harnessKind := strings.TrimSpace(worktree.HarnessKind)
		nativeID := strings.TrimSpace(worktree.NativeSessionID)
		if runID == "" || slug == "" || harnessKind == "" || nativeID == "" || !worktree.Identity.Complete() {
			continue
		}
		k := key{harness: harnessKind, session: nativeID, runID: runID}
		if _, ok := seen[k]; ok {
			continue
		}
		repo, ok := a.repository(slug)
		if !ok {
			continue
		}
		path, ok := resolveExistingDir(worktree.Path)
		if !ok {
			continue
		}
		probe, ok, probeErr := probeGitWorktree(ctx, path)
		if probeErr != nil || !ok || !sameDirectory(probe.toplevel, path) || probe.originRemote != repo.OriginURL {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
		}
		liveID := probe.physicalIdentity()
		if !liveID.Complete() || !worktree.Identity.Equal(liveID) {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, ManagedWorktree{
			RunID:           runID,
			RepositorySlug:  slug,
			Path:            probe.toplevel,
			HarnessKind:     harnessKind,
			NativeSessionID: nativeID,
			Identity:        worktree.Identity,
			gitDir:          probe.gitDir,
			gitCommonDir:    probe.gitCommonDir,
		})
	}
	return out, nil
}
