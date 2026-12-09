package collector

import (
	"context"
	"strings"
)

// ManagedWorktreeProvider supplies durable Symmetry-managed launch bindings
// (for example from state.Store's managed_launches table) without performing
// live Git/worktree probes during lookup. Live verification is separated from
// durable lookup so transient Git/filesystem probe failures yield
// OutboxAuthProofMissing (retaining staged managed batches for retry) instead
// of filtering out the durable record and treating it as revoked.
type ManagedWorktreeProvider func(ctx context.Context) ([]ManagedWorktree, error)

// ManagedWorktreeLookup looks up durable Symmetry-managed launch bindings for
// one exact (harnessKind, nativeSessionID / ownerSessionID) pair so authority
// checks perform a single keyed lookup instead of scanning all historical runs.
type ManagedWorktreeLookup func(ctx context.Context, harnessKind, nativeSessionID, ownerSessionID string) ([]ManagedWorktree, error)

// SetManagedProvider installs a dynamic managed worktree provider hook on an
// EnrolledAuthority. Static managed entries configured at startup remain
// authoritative; dynamic entries returned by provider are treated as durable
// bindings and verified live once at the point of use.
func (a *EnrolledAuthority) SetManagedProvider(provider ManagedWorktreeProvider) {
	a.managedMu.Lock()
	defer a.managedMu.Unlock()
	a.managedProvider = provider
	a.managedLookup = nil
}

// SetManagedLookup installs a keyed durable managed launch lookup hook on an
// EnrolledAuthority, avoiding full-table scans and redundant Git probes.
func (a *EnrolledAuthority) SetManagedLookup(lookup ManagedWorktreeLookup) {
	a.managedMu.Lock()
	defer a.managedMu.Unlock()
	a.managedLookup = lookup
	a.managedProvider = nil
}

// lookupDurableManaged returns all static and dynamic durable managed worktree
// records matching (harnessKind, nativeSessionID / ownerSessionID) WITHOUT
// running live Git probes. Callers verify the matched record once against the
// live probe (or disk) and distinguish transient probe failures
// (OutboxAuthProofMissing) from confirmed mismatches (OutboxAuthRevoked).
func (a *EnrolledAuthority) lookupDurableManaged(
	ctx context.Context,
	harnessKind string,
	nativeSessionID string,
	ownerSessionID string,
) ([]ManagedWorktree, error) {
	sessionOwner := ownerSessionID
	if sessionOwner == "" {
		sessionOwner = nativeSessionID
	}
	a.managedMu.RLock()
	lookup := a.managedLookup
	provider := a.managedProvider
	staticManaged := a.managed
	a.managedMu.RUnlock()

	type key struct {
		harness string
		session string
		runID   string
	}
	seen := make(map[key]struct{})
	out := make([]ManagedWorktree, 0, 2)
	appendIfMatch := func(m ManagedWorktree) {
		runID := strings.TrimSpace(m.RunID)
		hk := strings.TrimSpace(m.HarnessKind)
		nsid := strings.TrimSpace(m.NativeSessionID)
		if runID == "" || hk == "" || nsid == "" || !m.Identity.Complete() {
			return
		}
		if hk != harnessKind {
			return
		}
		if nsid != nativeSessionID && nsid != sessionOwner {
			return
		}
		k := key{harness: hk, session: nsid, runID: runID}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		m.RunID = runID
		m.RepositorySlug = strings.TrimSpace(m.RepositorySlug)
		m.HarnessKind = hk
		m.NativeSessionID = nsid
		out = append(out, m)
	}

	for _, m := range staticManaged {
		appendIfMatch(m)
	}
	var dynamic []ManagedWorktree
	var err error
	if lookup != nil {
		dynamic, err = lookup(ctx, harnessKind, nativeSessionID, sessionOwner)
	} else if provider != nil {
		dynamic, err = provider(ctx)
	}
	if err != nil {
		return nil, err
	}
	for _, m := range dynamic {
		appendIfMatch(m)
	}
	return out, nil
}

// resolveManagedRepo returns the enrolled Repository matching a durable
// ManagedWorktree against a completed gitWorktreeProbe. If the launch record
// carried an explicit RepositorySlug, it must match that exact enrolled
// repository and remote; otherwise (e.g. a launch recorded before repository
// slug resolution), match by the live probe's origin remote and root pin.
func (a *EnrolledAuthority) resolveManagedRepo(m ManagedWorktree, probe gitWorktreeProbe) (Repository, bool) {
	if m.RepositorySlug != "" {
		repo, ok := a.repository(m.RepositorySlug)
		if !ok || repo.OriginURL != probe.originRemote {
			return Repository{}, false
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			return Repository{}, false
		}
		return repo, true
	}
	for _, repo := range a.repos {
		if repo.OriginURL != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
		}
		return repo, true
	}
	return Repository{}, false
}

// matchesManagedProbe verifies that a durable ManagedWorktree matches a single
// completed live gitWorktreeProbe. Static startup entries already hold
// gitDir/gitCommonDir; dynamic durable entries verify their canonical worktree
// path and launch-time PhysicalIdentity (toplevel + gitDir + commonDir FS IDs).
func matchesManagedProbe(m ManagedWorktree, probe gitWorktreeProbe) bool {
	if !m.Identity.Equal(probe.physicalIdentity()) {
		return false
	}
	if m.Path != "" && !sameDirectory(m.Path, probe.toplevel) {
		return false
	}
	if m.gitDir != "" && !sameDirectory(m.gitDir, probe.gitDir) {
		return false
	}
	if m.gitCommonDir != "" && !sameDirectory(m.gitCommonDir, probe.gitCommonDir) {
		return false
	}
	return true
}
