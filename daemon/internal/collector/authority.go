package collector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Repository is one enrolled team repository. WorktreeRoot optionally pins the
// only checkout of it this daemon may collect from.
type Repository struct {
	Slug         string
	OriginURL    string
	WorktreeRoot string

	rootID string
}

// PhysicalIdentity pins the OS-native filesystem identity (dev/ino on Unix,
// vol/file-index on Windows) of a managed worktree captured at launch time.
// Every field must be non-empty and match exactly at authorization time,
// including after daemon restart when authority is reconstructed from durable
// run state.
type PhysicalIdentity struct {
	ToplevelID  string `json:"toplevel_id"`
	GitDirID    string `json:"git_dir_id"`
	CommonDirID string `json:"common_dir_id"`
}

func (p PhysicalIdentity) Complete() bool {
	return p.ToplevelID != "" && p.GitDirID != "" && p.CommonDirID != ""
}

func (p PhysicalIdentity) Equal(other PhysicalIdentity) bool {
	return p.Complete() && other.Complete() &&
		p.ToplevelID == other.ToplevelID &&
		p.GitDirID == other.GitDirID &&
		p.CommonDirID == other.CommonDirID
}

// CaptureWorktreeIdentity captures the launch-time physical filesystem identity
// of a Git worktree at path. Callers persist this with the trusted run/session
// binding so restarting the daemon cannot silently re-snapshot a directory
// replaced at the same pathname.
func CaptureWorktreeIdentity(ctx context.Context, path string) (PhysicalIdentity, error) {
	dir, ok := resolveExistingDir(path)
	if !ok {
		return PhysicalIdentity{}, fmt.Errorf("%w: worktree path %q is not a directory", ErrAuthorityConfig, path)
	}
	probe, ok, err := probeGitWorktree(ctx, dir)
	if err != nil || !ok || !sameDirectory(probe.toplevel, dir) {
		return PhysicalIdentity{}, fmt.Errorf("%w: %q is not a git worktree root", ErrAuthorityConfig, path)
	}
	id := probe.physicalIdentity()
	if !id.Complete() {
		return PhysicalIdentity{}, fmt.Errorf("%w: physical filesystem identity unavailable for %q", ErrAuthorityConfig, path)
	}
	return id, nil
}

// NewLaunchedManagedWorktree constructs a ManagedWorktree at the trusted daemon
// launch boundary by capturing the physical filesystem identity of path once.
// Callers must persist the returned ManagedWorktree.Identity with durable run
// state so NewEnrolledAuthority can verify exact physical identity across
// restarts without re-snapshotting a replaced directory.
func NewLaunchedManagedWorktree(ctx context.Context, worktree ManagedWorktree) (ManagedWorktree, error) {
	id, err := CaptureWorktreeIdentity(ctx, worktree.Path)
	if err != nil {
		return ManagedWorktree{}, err
	}
	worktree.Identity = id
	return worktree, nil
}

// ManagedWorktree is one daemon-launched run worktree bound to an exact Git
// worktree identity (toplevel + git-dir + common-dir) and qualified native
// session identity (HarnessKind + NativeSessionID). An ad-hoc session opened in
// the same directory, or a replaced checkout at the same pathname (even across
// daemon restart when Identity is persisted), does not satisfy the managed
// binding.
type ManagedWorktree struct {
	RunID           string
	RepositorySlug  string
	Path            string
	HarnessKind     string
	NativeSessionID string
	Identity        PhysicalIdentity

	gitDir       string
	gitCommonDir string
}

// Authorization is the verified provenance of one source. WorktreeRoot is a
// local path used only for scope proof and is never uploaded. AuthFingerprint
// is an opaque SHA-256 token derived at admission from the verified enrollment
// and physical root identity so pending outbox replay never persists raw CWD.
type Authorization struct {
	Origin           Origin
	RepositorySlug   string
	RunID            string
	WorktreeRoot     string
	AuthFingerprint  string
	EnrollmentDigest string
}

func (a Authorization) binding() Binding {
	return Binding{Origin: a.Origin, RepositorySlug: a.RepositorySlug, RunID: a.RunID}
}

// SourceAuthority decides which native sources this daemon may upload. No
// binding, no upload: filesystem adjacency and path spellings are not proof.
type SourceAuthority interface {
	Authorize(ctx context.Context, ref SourceRef) (Authorization, bool, error)
}

// OutboxAuthority is optionally implemented by authorities that can verify
// whether a previously staged binding is still durably enrolled even after
// the source's local CWD directory has been removed.
type OutboxAuthority interface {
	AuthorizeOutbox(ctx context.Context, ref OutboxAuthRef) (bool, error)
}

// OutboxAuthVerdict distinguishes confirmed authorization, confirmed
// revocation, and temporarily missing live proof (for example, an unpinned
// ad-hoc stage after a cold daemon restart before discovery re-proves the
// checkout's live physical identity).
type OutboxAuthVerdict int

const (
	// OutboxAuthRevoked confirms that the staged binding is no longer valid
	// (enrollment removed, remote changed, or physical identity mismatch) and
	// the pending stage should be reconciled and discarded.
	OutboxAuthRevoked OutboxAuthVerdict = iota
	// OutboxAuthAllowed confirms that the staged binding is currently valid and
	// replay may proceed immediately.
	OutboxAuthAllowed
	// OutboxAuthProofMissing means the enrollment still exists, but the
	// authority lacks live proof of the physical checkout (e.g. cold restart
	// before discovery populates the in-memory ad-hoc binding map). The engine
	// MUST NOT upload while proof is missing and MUST retain the stage until
	// trusted rediscovery re-establishes or disproves the binding.
	OutboxAuthProofMissing
)

// OutboxVerdictAuthority is optionally implemented by authorities that can
// distinguish missing live proof from confirmed revocation.
type OutboxVerdictAuthority interface {
	VerifyOutbox(ctx context.Context, ref OutboxAuthRef) (OutboxAuthVerdict, error)
}

// OutboxRediscoveryAuthority is optionally implemented by authorities that can
// re-verify a pending outbox stage using a rediscovered SourceRef without
// collapsing transient probe failures or missing subdirectories into confirmed
// revocation.
type OutboxRediscoveryAuthority interface {
	VerifyUnpinnedRediscovery(ctx context.Context, ref SourceRef, stage OutboxAuthRef) (OutboxAuthVerdict, error)
}

// AuthorityFunc adapts a function hook, primarily for tests and embedding.
type AuthorityFunc func(ctx context.Context, ref SourceRef) (Authorization, bool, error)

func (f AuthorityFunc) Authorize(ctx context.Context, ref SourceRef) (Authorization, bool, error) {
	return f(ctx, ref)
}

// EnrolledAuthority authorizes sources by their canonical initial cwd, Git
// worktree identity, and origin remote matched against enrolled repositories,
// or by an enrolled managed worktree whose remote matches the enrollment.
// For ad-hoc authorizations, it keeps an in-memory map from opaque
// AuthFingerprint to the admitted checkout's canonical toplevel path and
// PhysicalIdentity so outbox replay re-verifies the live Git checkout
// (worktree physical identity + live origin remote) without ever persisting
// raw paths into OutboxStage.
type EnrolledAuthority struct {
	repos           []Repository
	managed         []ManagedWorktree
	managedMu       sync.RWMutex
	managedProvider ManagedWorktreeProvider
	managedLookup   ManagedWorktreeLookup
	adHocMu         sync.RWMutex
	adHocBindings   map[string]adHocWorktreeBinding
}

type adHocWorktreeBinding struct {
	repoSlug string
	toplevel string
	identity PhysicalIdentity
}

func NewEnrolledAuthority(repos []Repository, managed []ManagedWorktree) (*EnrolledAuthority, error) {
	authority := &EnrolledAuthority{
		adHocBindings: make(map[string]adHocWorktreeBinding),
	}
	for _, repo := range repos {
		slug := strings.TrimSpace(repo.Slug)
		remote := normalizeRemoteURL(repo.OriginURL)
		if slug == "" || remote == "" {
			return nil, fmt.Errorf("%w: %q", ErrAuthorityConfig, repo.Slug)
		}
		entry := Repository{Slug: slug, OriginURL: remote}
		if repo.WorktreeRoot != "" {
			root, ok := resolveExistingDir(repo.WorktreeRoot)
			if !ok {
				return nil, fmt.Errorf("%w: %q worktree root is not a directory", ErrAuthorityConfig, slug)
			}
			rootID := dirFileID(root)
			if rootID == "" {
				return nil, fmt.Errorf("%w: %q worktree root physical identity unavailable", ErrAuthorityConfig, slug)
			}
			entry.WorktreeRoot = root
			entry.rootID = rootID
		}
		authority.repos = append(authority.repos, entry)
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), gitProbeTimeout)
	defer cancel()
	for _, worktree := range managed {
		path, ok := resolveExistingDir(worktree.Path)
		if !ok || strings.TrimSpace(worktree.RunID) == "" || strings.TrimSpace(worktree.RepositorySlug) == "" ||
			strings.TrimSpace(worktree.HarnessKind) == "" || strings.TrimSpace(worktree.NativeSessionID) == "" {
			return nil, fmt.Errorf("%w: managed worktree %q", ErrAuthorityConfig, worktree.RunID)
		}
		slug := strings.TrimSpace(worktree.RepositorySlug)
		repo, ok := authority.repository(slug)
		if !ok {
			return nil, fmt.Errorf("%w: managed worktree %q names unenrolled repository %q", ErrAuthorityConfig, worktree.RunID, slug)
		}
		probe, ok, err := probeGitWorktree(probeCtx, path)
		if err != nil || !ok || !sameDirectory(probe.toplevel, path) || probe.originRemote != repo.OriginURL {
			return nil, fmt.Errorf("%w: managed worktree %q failed git identity verification", ErrAuthorityConfig, worktree.RunID)
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			return nil, fmt.Errorf("%w: managed worktree %q violates repository worktree root pin", ErrAuthorityConfig, worktree.RunID)
		}
		liveID := probe.physicalIdentity()
		if !liveID.Complete() {
			return nil, fmt.Errorf("%w: managed worktree %q physical filesystem identity unavailable", ErrAuthorityConfig, worktree.RunID)
		}
		pinnedID := worktree.Identity
		if !pinnedID.Complete() {
			return nil, fmt.Errorf("%w: managed worktree %q missing launch-time physical identity", ErrAuthorityConfig, worktree.RunID)
		}
		if !pinnedID.Equal(liveID) {
			return nil, fmt.Errorf("%w: managed worktree %q physical identity mismatch (replaced checkout)", ErrAuthorityConfig, worktree.RunID)
		}
		authority.managed = append(authority.managed, ManagedWorktree{
			RunID:           strings.TrimSpace(worktree.RunID),
			RepositorySlug:  slug,
			Path:            probe.toplevel,
			HarnessKind:     strings.TrimSpace(worktree.HarnessKind),
			NativeSessionID: strings.TrimSpace(worktree.NativeSessionID),
			Identity:        pinnedID,
			gitDir:          probe.gitDir,
			gitCommonDir:    probe.gitCommonDir,
		})
	}
	if len(authority.repos) == 0 {
		return nil, fmt.Errorf("%w: no repositories enrolled", ErrAuthorityConfig)
	}
	return authority, nil
}

func (a *EnrolledAuthority) Authorize(ctx context.Context, ref SourceRef) (Authorization, bool, error) {
	if err := ctx.Err(); err != nil {
		return Authorization{}, false, err
	}
	cwd, ok, cwdErr := resolveExistingDirChecked(ref.CWD)
	if cwdErr != nil {
		return Authorization{}, false, cwdErr
	}
	if !ok {
		return Authorization{}, false, nil
	}
	probe, ok, err := probeGitWorktree(ctx, cwd)
	if err != nil {
		if ctx.Err() != nil {
			return Authorization{}, false, ctx.Err()
		}
		return Authorization{}, false, err
	}
	if !ok {
		return Authorization{}, false, nil
	}
	auth, admitted, _, err := a.authorizeFromProbe(ctx, ref, cwd, probe, true)
	return auth, admitted, err
}

// authorizeFromProbe evaluates the live admission policy (managed session
// claim precedence first, then enrolled repository ad-hoc admission) for an
// already-completed gitWorktreeProbe. incompleteProof is true when an enrolled
// ad-hoc repository matched but physical filesystem identity could not be read
// (so callers distinguish an incomplete probe from a confirmed revocation).
func (a *EnrolledAuthority) authorizeFromProbe(
	ctx context.Context,
	ref SourceRef,
	resolvedCWD string,
	probe gitWorktreeProbe,
	rememberAdHoc bool,
) (auth Authorization, admitted bool, incompleteProof bool, err error) {
	sessionOwner := ref.OwnerSessionID
	if sessionOwner == "" {
		sessionOwner = ref.NativeSessionID
	}
	managedList, err := a.lookupDurableManaged(ctx, ref.Kind, ref.NativeSessionID, sessionOwner)
	if err != nil {
		return Authorization{}, false, true, err
	}
	if len(managedList) > 0 {
		if !probe.physicalIdentity().Complete() {
			return Authorization{}, false, true, nil
		}
		// Iterate ALL durable launch candidates and select the candidate whose
		// live physical worktree identity matches the probed source. A stale
		// historical launch on a removed checkout MUST NOT shadow a later valid
		// matching candidate.
		for _, managed := range managedList {
			if !matchesManagedProbe(managed, probe) {
				continue
			}
			repo, ok := a.resolveManagedRepo(managed, probe)
			if !ok {
				continue
			}
			fp := managedAuthFingerprint(repo, managed)
			return Authorization{
				Origin:           OriginSymmetryRun,
				RepositorySlug:   repo.Slug,
				RunID:            managed.RunID,
				WorktreeRoot:     probe.toplevel,
				AuthFingerprint:  fp,
				EnrollmentDigest: repoEnrollmentDigest(repo),
			}, true, false, nil
		}
		// Durable managed launch bindings exist for this (harness, session)
		// but none match the live source's physical identity/repository: deny
		// without falling through to ad-hoc admission.
		return Authorization{}, false, false, nil
	}
	for _, repo := range a.repos {
		if repo.OriginURL != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
		}
		// P1-2: Explicitly exclude ad-hoc sources whose initial CWD is $HOME,
		// a filesystem root (e.g. `/` or `C:\`), or a multi-repo parent
		// directory — even when that directory or an enclosing directory is
		// itself an enrolled Git repository. Fail closed whenever exclusion
		// proof is unavailable (unreadable directory, non-ErrNotExist .git stat
		// error, or $HOME resolution error) so an inconclusive check NEVER
		// admits or uploads an ad-hoc source.
		switch exclState, exclErr := checkAdHocCWDExclusion(resolvedCWD); exclState {
		case cwdExclusionExcluded:
			return Authorization{}, false, false, nil
		case cwdExclusionUnavailable:
			return Authorization{}, false, true, exclErr
		}
		id := probe.physicalIdentity()
		if !id.Complete() {
			return Authorization{}, false, true, nil
		}
		fp := adHocAuthFingerprint(repo, id)
		if rememberAdHoc {
			a.rememberAdHocBinding(fp, adHocWorktreeBinding{
				repoSlug: repo.Slug,
				toplevel: probe.toplevel,
				identity: id,
			})
		}
		return Authorization{
			Origin:           OriginLocalAdhoc,
			RepositorySlug:   repo.Slug,
			WorktreeRoot:     probe.toplevel,
			AuthFingerprint:  fp,
			EnrollmentDigest: repoEnrollmentDigest(repo),
		}, true, false, nil
	}
	return Authorization{}, false, false, nil
}

func (a *EnrolledAuthority) AuthorizeOutbox(ctx context.Context, ref OutboxAuthRef) (bool, error) {
	verdict, err := a.VerifyOutbox(ctx, ref)
	if err != nil {
		return false, err
	}
	return verdict == OutboxAuthAllowed, nil
}

func (a *EnrolledAuthority) VerifyOutbox(ctx context.Context, ref OutboxAuthRef) (OutboxAuthVerdict, error) {
	if err := ctx.Err(); err != nil {
		return OutboxAuthRevoked, err
	}
	if !isHexSHA256(ref.AuthFingerprint) {
		return OutboxAuthRevoked, nil
	}
	repo, ok := a.repository(ref.Binding.RepositorySlug)
	if !ok {
		return OutboxAuthRevoked, nil
	}
	if ref.EnrollmentDigest != "" && ref.EnrollmentDigest != repoEnrollmentDigest(repo) {
		return OutboxAuthRevoked, nil
	}
	switch ref.Binding.Origin {
	case OriginSymmetryRun:
		sessionOwner := ref.OwnerSessionID
		if sessionOwner == "" {
			sessionOwner = ref.NativeSessionID
		}
		managedList, err := a.lookupDurableManaged(ctx, ref.Kind, ref.NativeSessionID, sessionOwner)
		if err != nil {
			return OutboxAuthProofMissing, err
		}
		for _, managed := range managedList {
			if managed.RunID != ref.Binding.RunID {
				continue
			}
			if managed.RepositorySlug != "" && managed.RepositorySlug != repo.Slug {
				continue
			}
			if managedAuthFingerprint(repo, managed) != ref.AuthFingerprint {
				continue
			}
			// Re-verify the managed worktree on disk once if still present so
			// a replaced checkout at the same pathname revokes replay, while a
			// transient Git or filesystem probe error returns
			// OutboxAuthProofMissing (retaining the staged batch for retry)
			// instead of falsely revoking it.
			if resolvedPath, exists, dirErr := resolveExistingDirChecked(managed.Path); dirErr != nil {
				return OutboxAuthProofMissing, dirErr
			} else if exists {
				probe, ok, err := probeGitWorktree(ctx, resolvedPath)
				if err != nil {
					if ctx.Err() != nil {
						return OutboxAuthProofMissing, ctx.Err()
					}
					return OutboxAuthProofMissing, err
				}
				if !ok {
					return OutboxAuthRevoked, nil
				}
				if !probe.physicalIdentity().Complete() {
					return OutboxAuthProofMissing, nil
				}
				if !matchesManagedProbe(managed, probe) || probe.originRemote != repo.OriginURL {
					return OutboxAuthRevoked, nil
				}
				if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
					return OutboxAuthRevoked, nil
				}
			}
			return OutboxAuthAllowed, nil
		}
		return OutboxAuthRevoked, nil
	case OriginLocalAdhoc:
		// If an enrolled managed claim now owns this harness/native session,
		// an older local_adhoc stage is superseded and MUST be revoked.
		sessionOwner := ref.OwnerSessionID
		if sessionOwner == "" {
			sessionOwner = ref.NativeSessionID
		}
		managedList, err := a.lookupDurableManaged(ctx, ref.Kind, ref.NativeSessionID, sessionOwner)
		if err != nil {
			return OutboxAuthProofMissing, err
		}
		for _, managed := range managedList {
			if managed.RepositorySlug != "" {
				if _, enrolled := a.repository(managed.RepositorySlug); !enrolled {
					continue
				}
			}
			if resolvedPath, exists, dirErr := resolveExistingDirChecked(managed.Path); dirErr != nil {
				return OutboxAuthProofMissing, dirErr
			} else if !exists {
				continue
			} else {
				probe, ok, probeErr := probeGitWorktree(ctx, resolvedPath)
				if probeErr != nil {
					return OutboxAuthProofMissing, probeErr
				}
				if !ok || !matchesManagedProbe(managed, probe) {
					continue
				}
				if _, enrolled := a.resolveManagedRepo(managed, probe); !enrolled {
					continue
				}
				return OutboxAuthRevoked, nil
			}
		}
		if repo.WorktreeRoot != "" {
			// For a root-pinned repository, probe the live pinned Git worktree
			// directly so both physical worktree identity AND live origin remote
			// are re-verified even across daemon restart without persisting CWD.
			if _, exists, dirErr := resolveExistingDirChecked(repo.WorktreeRoot); dirErr != nil {
				return OutboxAuthProofMissing, dirErr
			} else if !exists {
				return OutboxAuthRevoked, nil
			}
			if liveRootID := dirFileID(repo.WorktreeRoot); liveRootID == "" || liveRootID != repo.rootID {
				return OutboxAuthRevoked, nil
			}
			probe, ok, err := probeGitWorktree(ctx, repo.WorktreeRoot)
			if err != nil {
				if ctx.Err() != nil {
					return OutboxAuthRevoked, ctx.Err()
				}
				return OutboxAuthProofMissing, err
			}
			if !ok || !sameDirectory(repo.WorktreeRoot, probe.toplevel) || probe.originRemote != repo.OriginURL {
				return OutboxAuthRevoked, nil
			}
			liveID := probe.physicalIdentity()
			if !liveID.Complete() {
				return OutboxAuthProofMissing, nil
			}
			if adHocAuthFingerprint(repo, liveID) == ref.AuthFingerprint {
				return OutboxAuthAllowed, nil
			}
			return OutboxAuthRevoked, nil
		}
		// For an unpinned ad-hoc repository, replay MUST prove the live
		// admitted checkout still has the exact same physical Git worktree
		// identity and origin remote. When the enrolled repository still exists
		// but this fresh authority instance has not yet discovered that
		// checkout's live binding (cold restart), report OutboxAuthProofMissing
		// so the engine withholds upload while retaining the pending stage for
		// trusted rediscovery instead of destroying a replayable outbox.
		binding, known := a.lookupAdHocBinding(ref.AuthFingerprint)
		if !known {
			return OutboxAuthProofMissing, nil
		}
		if binding.repoSlug != repo.Slug || !binding.identity.Complete() {
			return OutboxAuthRevoked, nil
		}
		if adHocAuthFingerprint(repo, binding.identity) != ref.AuthFingerprint {
			return OutboxAuthRevoked, nil
		}
		if _, exists, dirErr := resolveExistingDirChecked(binding.toplevel); dirErr != nil {
			return OutboxAuthProofMissing, dirErr
		} else if !exists {
			return OutboxAuthRevoked, nil
		}
		probe, ok, err := probeGitWorktree(ctx, binding.toplevel)
		if err != nil {
			if ctx.Err() != nil {
				return OutboxAuthRevoked, ctx.Err()
			}
			return OutboxAuthProofMissing, err
		}
		if !ok || !sameDirectory(binding.toplevel, probe.toplevel) || probe.originRemote != repo.OriginURL {
			return OutboxAuthRevoked, nil
		}
		liveID := probe.physicalIdentity()
		if !liveID.Complete() {
			return OutboxAuthProofMissing, nil
		}
		if !binding.identity.Equal(liveID) {
			return OutboxAuthRevoked, nil
		}
		return OutboxAuthAllowed, nil
	default:
		return OutboxAuthRevoked, nil
	}
}

func (a *EnrolledAuthority) rememberAdHocBinding(fp string, binding adHocWorktreeBinding) {
	a.adHocMu.Lock()
	defer a.adHocMu.Unlock()
	if a.adHocBindings == nil {
		a.adHocBindings = make(map[string]adHocWorktreeBinding)
	}
	a.adHocBindings[fp] = binding
}

func (a *EnrolledAuthority) lookupAdHocBinding(fp string) (adHocWorktreeBinding, bool) {
	a.adHocMu.RLock()
	defer a.adHocMu.RUnlock()
	b, ok := a.adHocBindings[fp]
	return b, ok
}

// managedAuthFingerprint computes an opaque SHA-256 fingerprint binding a
// managed run authorization to its exact enrolled repository, remote URL,
// optional pinned root identity, run ID, harness/session, and launch-time
// physical worktree identity.
func managedAuthFingerprint(repo Repository, m ManagedWorktree) string {
	parts := strings.Join([]string{
		"managed",
		repo.Slug,
		repo.OriginURL,
		repo.rootID,
		m.RunID,
		m.HarnessKind,
		m.NativeSessionID,
		m.Identity.ToplevelID,
		m.Identity.GitDirID,
		m.Identity.CommonDirID,
	}, "\x00")
	return hashHex([]byte(parts))
}

func repoEnrollmentDigest(repo Repository) string {
	parts := strings.Join([]string{
		"repo",
		repo.Slug,
		repo.OriginURL,
		repo.rootID,
	}, "\x00")
	return hashHex([]byte(parts))
}

// adHocAuthFingerprint computes an opaque SHA-256 fingerprint binding an
// ad-hoc authorization to its exact enrolled repository slug, normalized
// origin remote URL, optional pinned worktree root physical identity, and the
// admitted Git worktree's full PhysicalIdentity (toplevel + git-dir + common-dir).
// Re-enrolling the same slug for a different origin URL, replacing the checkout,
// or changing its Git identity produces a different fingerprint and revokes replay.
func adHocAuthFingerprint(repo Repository, id PhysicalIdentity) string {
	parts := strings.Join([]string{
		"adhoc",
		repo.Slug,
		repo.OriginURL,
		repo.rootID,
		id.ToplevelID,
		id.GitDirID,
		id.CommonDirID,
	}, "\x00")
	return hashHex([]byte(parts))
}

func (m ManagedWorktree) matchesWorktree(probe gitWorktreeProbe) bool {
	if !sameDirectory(m.Path, probe.toplevel) ||
		!sameDirectory(m.gitDir, probe.gitDir) ||
		!sameDirectory(m.gitCommonDir, probe.gitCommonDir) {
		return false
	}
	// Fail closed when either side lacks a complete physical identity.
	if !m.Identity.Equal(probe.physicalIdentity()) {
		return false
	}
	return true
}

func (a *EnrolledAuthority) repository(slug string) (Repository, bool) {
	for _, repo := range a.repos {
		if repo.Slug == slug {
			return repo, true
		}
	}
	return Repository{}, false
}

// MatchEnrolledRepositorySlug resolves which enrolled repository owns path by
// probing its live Git worktree origin remote (and optional worktree root pin).
func MatchEnrolledRepositorySlug(ctx context.Context, repos []Repository, path string) (string, bool) {
	dir, ok := resolveExistingDir(path)
	if !ok {
		return "", false
	}
	probe, ok, err := probeGitWorktree(ctx, dir)
	if err != nil || !ok {
		return "", false
	}
	for _, repo := range repos {
		remote := normalizeRemoteURL(repo.OriginURL)
		if remote == "" || remote != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" {
			root, rootOK := resolveExistingDir(repo.WorktreeRoot)
			if !rootOK || !sameDirectory(root, probe.toplevel) {
				continue
			}
		}
		return strings.TrimSpace(repo.Slug), true
	}
	return "", false
}

// VerifyUnpinnedRediscovery evaluates a rediscovered source's CWD when an
// unpinned ad-hoc outbox stage is currently pending with missing live proof.
// It returns:
//   - (OutboxAuthAllowed, nil): live probe reproduced the exact staged binding.
//   - (OutboxAuthRevoked, nil): enrollment changed, or a live probe positively
//     disproved the staged binding (not a Git repo, different remote, or
//     replaced checkout with a different physical identity).
//   - (OutboxAuthProofMissing, err): proof is temporarily unavailable (e.g.
//     transient Git probe failure/timeout or missing subdirectory path) so the
//     caller MUST retain the stage and skip new work rather than discarding it.
func (a *EnrolledAuthority) VerifyUnpinnedRediscovery(
	ctx context.Context,
	ref SourceRef,
	stage OutboxAuthRef,
) (OutboxAuthVerdict, error) {
	verdict, err := a.VerifyOutbox(ctx, stage)
	if err != nil || verdict != OutboxAuthProofMissing {
		return verdict, err
	}
	cwd, exists, dirErr := resolveExistingDirChecked(ref.CWD)
	if dirErr != nil {
		return OutboxAuthProofMissing, dirErr
	}
	if !exists {
		// A temporarily missing recorded subdirectory is not positive proof
		// that the checkout was replaced or unenrolled.
		return OutboxAuthProofMissing, nil
	}
	probe, ok, err := probeGitWorktree(ctx, cwd)
	if err != nil {
		if ctx.Err() != nil {
			return OutboxAuthProofMissing, ctx.Err()
		}
		return OutboxAuthProofMissing, err
	}
	if !ok {
		return OutboxAuthRevoked, nil
	}
	// Evaluate the full live admission policy (including managed session claim
	// precedence) so a newly admitted managed run claim supersedes and revokes
	// an older local_adhoc outbox stage instead of replaying stale provenance.
	current, admitted, incompleteProof, err := a.authorizeFromProbe(ctx, ref, cwd, probe, false)
	if err != nil {
		return OutboxAuthProofMissing, err
	}
	if incompleteProof {
		return OutboxAuthProofMissing, nil
	}
	if !admitted {
		return OutboxAuthRevoked, nil
	}
	if stage.Binding.Origin != current.Origin ||
		stage.Binding.RepositorySlug != current.RepositorySlug ||
		stage.Binding.RunID != current.RunID {
		return OutboxAuthRevoked, nil
	}
	if stage.EnrollmentDigest != "" && stage.EnrollmentDigest != current.EnrollmentDigest {
		return OutboxAuthRevoked, nil
	}
	if current.AuthFingerprint != stage.AuthFingerprint {
		return OutboxAuthRevoked, nil
	}
	if current.Origin == OriginLocalAdhoc {
		id := probe.physicalIdentity()
		if !id.Complete() {
			return OutboxAuthProofMissing, nil
		}
		a.rememberAdHocBinding(current.AuthFingerprint, adHocWorktreeBinding{
			repoSlug: current.RepositorySlug,
			toplevel: probe.toplevel,
			identity: id,
		})
	}
	return OutboxAuthAllowed, nil
}

func resolveExistingDir(path string) (string, bool) {
	resolved, ok := resolveCanonicalExisting(path)
	if !ok {
		return "", false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return resolved, true
}

func resolveExistingDirChecked(path string) (string, bool, error) {
	if strings.TrimSpace(path) == "" {
		return "", false, nil
	}
	resolved, ok := resolveCanonicalExisting(path)
	if !ok {
		if !filepath.IsAbs(path) || ambiguousPath(runtime.GOOS, path) {
			return "", false, nil
		}
		// Distinguish definite non-existence / non-directory from
		// inconclusive canonicalization or OS errors.
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		if !info.IsDir() {
			return "", false, nil
		}
		// os.Stat proved a directory exists, yet canonicalization failed
		// (e.g. relative path, symlink loop, or unresolvable component).
		return "", false, fmt.Errorf("collector: cannot canonicalize directory %q", path)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, nil
	}
	return resolved, true, nil
}

// resolveHomeDirChecked resolves the value returned by os.UserHomeDir for $HOME
// exclusion checks. Relative values (such as "." or "link/..") are resolved
// component-by-component against os.Getwd() BEFORE collapsing ".." so symlink
// parent semantics are preserved; any remaining non-definite failure (except
// definite non-existence or non-directory) returns an error so callers fail
// closed and withhold.
func resolveHomeDirChecked(home string) (string, bool, error) {
	trimmed := strings.TrimSpace(home)
	if trimmed == "" {
		return "", false, errors.New("collector: user home directory unavailable")
	}
	if ambiguousPath(runtime.GOOS, trimmed) {
		return "", false, fmt.Errorf("collector: ambiguous user home directory %q", trimmed)
	}
	if filepath.IsAbs(trimmed) {
		return resolveExistingDirChecked(trimmed)
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", false, fmt.Errorf("collector: resolve relative home directory %q: %w", trimmed, err)
	}
	resolvedWD, ok := resolveCanonicalExisting(wd)
	if !ok {
		return "", false, fmt.Errorf("collector: cannot canonicalize cwd %q for relative home %q", wd, trimmed)
	}
	resolved, missing, ok := resolvePathComponents(resolvedWD, trimmed, false)
	if ok && !missing {
		info, err := os.Stat(resolved)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		if !info.IsDir() {
			return "", false, nil
		}
		return resolved, true, nil
	}
	// Distinguish definite non-existence / non-directory from inconclusive
	// canonicalization (e.g. symlink loop or permission error).
	info, err := os.Stat(trimmed)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.IsDir() {
		return "", false, nil
	}
	return "", false, fmt.Errorf("collector: cannot canonicalize relative home directory %q", trimmed)
}

func sameDirectory(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(left, right)
}

// userHomeDirFn is injectable in unit tests so $HOME exclusion can be verified
// deterministically without mutating the operator's real home directory.
var userHomeDirFn = os.UserHomeDir
var readDirFn = os.ReadDir
var statPathFn = os.Stat

type cwdExclusionState int

const (
	cwdExclusionClear cwdExclusionState = iota
	cwdExclusionExcluded
	cwdExclusionUnavailable
)

func excludedAdHocCWD(resolvedCWD string) bool {
	state, _ := checkAdHocCWDExclusion(resolvedCWD)
	return state == cwdExclusionExcluded
}

// checkAdHocCWDExclusion classifies a resolved canonical CWD into one of three
// states for local_adhoc admission and cold rediscovery:
//   - cwdExclusionExcluded: positively excluded (filesystem root, $HOME, or
//     multi-repo parent with >= 2 direct child directories containing `.git`).
//   - cwdExclusionClear: positively verified clear of all exclusions.
//   - cwdExclusionUnavailable: exclusion proof could not be established
//     (e.g. $HOME lookup failed, os.ReadDir failed, or a child `.git` stat
//     returned an error other than os.ErrNotExist); callers MUST fail closed
//     and never admit or upload on unavailable proof.
func checkAdHocCWDExclusion(resolvedCWD string) (cwdExclusionState, error) {
	if resolvedCWD == "" {
		return cwdExclusionExcluded, nil
	}
	if isFilesystemRoot(resolvedCWD) {
		return cwdExclusionExcluded, nil
	}
	home, homeErr := userHomeDirFn()
	if homeErr != nil || strings.TrimSpace(home) == "" {
		if homeErr == nil {
			homeErr = errors.New("collector: user home directory unavailable")
		}
		return cwdExclusionUnavailable, homeErr
	}
	resolvedHome, homeExists, homeDirErr := resolveHomeDirChecked(home)
	if homeDirErr != nil {
		return cwdExclusionUnavailable, homeDirErr
	}
	if homeExists && sameDirectory(resolvedCWD, resolvedHome) {
		return cwdExclusionExcluded, nil
	}
	return checkMultiRepoParent(resolvedCWD)
}

func isFilesystemRoot(path string) bool {
	cleaned := filepath.Clean(path)
	return filepath.Dir(cleaned) == cleaned
}

func checkMultiRepoParent(dir string) (cwdExclusionState, error) {
	entries, err := readDirFn(dir)
	if err != nil {
		return cwdExclusionUnavailable, err
	}
	childRepos := 0
	var proofErr error
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		if !entry.IsDir() {
			// Follow symlinks to directories only when checking for child repos.
			if entry.Type()&os.ModeSymlink == 0 {
				continue
			}
			info, serr := statPathFn(filepath.Join(dir, name))
			if serr != nil {
				if !os.IsNotExist(serr) && !errors.Is(serr, os.ErrNotExist) && proofErr == nil {
					proofErr = serr
				}
				continue
			}
			if !info.IsDir() {
				continue
			}
		}
		_, gerr := statPathFn(filepath.Join(dir, name, ".git"))
		if gerr == nil {
			childRepos++
			if childRepos >= 2 {
				return cwdExclusionExcluded, nil
			}
			continue
		}
		if !os.IsNotExist(gerr) && !errors.Is(gerr, os.ErrNotExist) && proofErr == nil {
			proofErr = gerr
		}
	}
	if proofErr != nil {
		return cwdExclusionUnavailable, proofErr
	}
	return cwdExclusionClear, nil
}

var (
	_ SourceAuthority            = (*EnrolledAuthority)(nil)
	_ OutboxAuthority            = (*EnrolledAuthority)(nil)
	_ OutboxVerdictAuthority     = (*EnrolledAuthority)(nil)
	_ OutboxRediscoveryAuthority = (*EnrolledAuthority)(nil)
)
