package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const gitProbeTimeout = 5 * time.Second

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
	repos         []Repository
	managed       []ManagedWorktree
	adHocMu       sync.RWMutex
	adHocBindings map[string]adHocWorktreeBinding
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
	auth, admitted, _, err := a.authorizeFromProbe(ref, probe, true)
	return auth, admitted, err
}

// authorizeFromProbe evaluates the live admission policy (managed session
// claim precedence first, then enrolled repository ad-hoc admission) for an
// already-completed gitWorktreeProbe. incompleteProof is true when an enrolled
// ad-hoc repository matched but physical filesystem identity could not be read
// (so callers distinguish an incomplete probe from a confirmed revocation).
func (a *EnrolledAuthority) authorizeFromProbe(
	ref SourceRef,
	probe gitWorktreeProbe,
	rememberAdHoc bool,
) (auth Authorization, admitted bool, incompleteProof bool, err error) {
	sessionOwner := ref.OwnerSessionID
	if sessionOwner == "" {
		sessionOwner = ref.NativeSessionID
	}
	for _, managed := range a.managed {
		if managed.HarnessKind != ref.Kind {
			continue
		}
		if managed.NativeSessionID != ref.NativeSessionID && managed.NativeSessionID != sessionOwner {
			continue
		}
		if !managed.matchesWorktree(probe) {
			return Authorization{}, false, false, nil
		}
		repo, ok := a.repository(managed.RepositorySlug)
		if !ok || repo.OriginURL != probe.originRemote {
			return Authorization{}, false, false, nil
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			return Authorization{}, false, false, nil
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
	for _, repo := range a.repos {
		if repo.OriginURL != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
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
		for _, managed := range a.managed {
			if managed.RunID != ref.Binding.RunID || managed.RepositorySlug != repo.Slug {
				continue
			}
			if managed.HarnessKind != ref.Kind {
				continue
			}
			if managed.NativeSessionID != ref.NativeSessionID && managed.NativeSessionID != sessionOwner {
				continue
			}
			if managedAuthFingerprint(repo, managed) != ref.AuthFingerprint {
				continue
			}
			// Re-verify the managed worktree on disk if still present so a
			// replaced checkout at the same pathname revokes replay.
			if _, exists, dirErr := resolveExistingDirChecked(managed.Path); dirErr != nil {
				return OutboxAuthProofMissing, dirErr
			} else if exists {
				probe, ok, err := probeGitWorktree(ctx, managed.Path)
				if err != nil {
					if ctx.Err() != nil {
						return OutboxAuthRevoked, ctx.Err()
					}
					return OutboxAuthProofMissing, err
				}
				if !ok || !managed.matchesWorktree(probe) || probe.originRemote != repo.OriginURL {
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
		for _, managed := range a.managed {
			if managed.HarnessKind == ref.Kind &&
				(managed.NativeSessionID == ref.NativeSessionID || managed.NativeSessionID == sessionOwner) {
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
	current, admitted, incompleteProof, err := a.authorizeFromProbe(ref, probe, false)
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
		// Distinguish non-existence / not-a-dir from transient OS errors where possible.
		if _, err := os.Stat(path); err != nil && !os.IsNotExist(err) && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		return "", false, nil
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

type gitWorktreeProbe struct {
	toplevel     string
	gitDir       string
	gitCommonDir string
	originRemote string
	toplevelID   string
	gitDirID     string
	commonDirID  string
}

func (p gitWorktreeProbe) physicalIdentity() PhysicalIdentity {
	return PhysicalIdentity{
		ToplevelID:  p.toplevelID,
		GitDirID:    p.gitDirID,
		CommonDirID: p.commonDirID,
	}
}

// probeGitWorktree queries native git read-only to verify that dir belongs to
// an actual working tree, resolve its toplevel, git-dir, and git-common-dir,
// and read the effective origin remote URL.
// A non-nil error indicates a transient/operational probe failure (e.g. context
// timeout, signal kill, exec failure, or output cap exceeded); a clean Git
// exit saying dir is not a working tree or has no origin remote returns
// (zero, false, nil) so callers distinguish positive non-match from transient
// probe failure.
var runGitReadOnlyFn = runGitReadOnly

func probeGitWorktree(ctx context.Context, dir string) (gitWorktreeProbe, bool, error) {
	out, err := runGitReadOnlyFn(ctx, dir,
		"rev-parse", "--path-format=absolute", "--is-inside-work-tree",
		"--show-toplevel", "--git-dir", "--git-common-dir",
	)
	if err != nil {
		if isGitStderrMatch(err, "not a git repository", "must be run in a work tree") {
			return gitWorktreeProbe{}, false, nil
		}
		return gitWorktreeProbe{}, false, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return gitWorktreeProbe{}, false, errors.New("collector: incomplete git rev-parse output")
	}
	if strings.TrimSpace(lines[0]) == "false" {
		return gitWorktreeProbe{}, false, nil
	}
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "true" {
		return gitWorktreeProbe{}, false, errors.New("collector: incomplete git rev-parse output")
	}
	toplevel, err := requireProbeDir(lines[1], "git toplevel")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	gitDir, err := requireProbeDir(lines[2], "git-dir")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	gitCommonDir, err := requireProbeDir(lines[3], "git-common-dir")
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	remoteOut, err := runGitReadOnlyFn(ctx, toplevel, "remote", "get-url", "origin")
	if err != nil {
		if isGitStderrMatch(err, "no such remote") {
			return gitWorktreeProbe{}, false, nil
		}
		return gitWorktreeProbe{}, false, err
	}
	remote := normalizeRemoteURL(remoteOut)
	if remote == "" {
		return gitWorktreeProbe{}, false, nil
	}
	return gitWorktreeProbe{
		toplevel:     toplevel,
		gitDir:       gitDir,
		gitCommonDir: gitCommonDir,
		originRemote: remote,
		toplevelID:   dirFileID(toplevel),
		gitDirID:     dirFileID(gitDir),
		commonDirID:  dirFileID(gitCommonDir),
	}, true, nil
}

func requireProbeDir(raw, label string) (string, error) {
	resolved, ok, err := resolveExistingDirChecked(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("collector: %s disappeared during probe", label)
	}
	return resolved, nil
}

// gitCommandExitError captures a non-zero git exit with bounded stderr to
// distinguish positive negative verdicts from operational/transient errors.
type gitCommandExitError struct {
	code   int
	stderr string
	err    error
}

func (e *gitCommandExitError) Error() string {
	if e.stderr != "" {
		return fmt.Sprintf("%v: %s", e.err, e.stderr)
	}
	return e.err.Error()
}

func (e *gitCommandExitError) Unwrap() error { return e.err }

// isGitStderrMatch reports whether err is a clean non-zero git exit whose
// stderr contains any of the specified positive-verdict substrings.
func isGitStderrMatch(err error, needles ...string) bool {
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var gitErr *gitCommandExitError
	if !errors.As(err, &gitErr) {
		return false
	}
	lower := strings.ToLower(gitErr.stderr)
	for _, needle := range needles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

type boundedWriter struct {
	buf             bytes.Buffer
	limit           int
	over            bool
	discardOverflow bool
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.buf.Len()
	if remaining > 0 {
		take := len(p)
		if take > remaining {
			take = remaining
		}
		w.buf.Write(p[:take])
	}
	if len(p) > remaining {
		w.over = true
		if w.discardOverflow {
			return len(p), nil
		}
		return 0, errors.New("collector: git probe output exceeds limit")
	}
	return len(p), nil
}

func runGitReadOnly(ctx context.Context, dir string, args ...string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, gitProbeTimeout)
	defer cancel()
	cmdArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(probeCtx, "git", cmdArgs...)
	cmd.Env = sanitizedGitEnv()
	stdout := &boundedWriter{limit: MaxGitProbeOutputBytes}
	stderr := &boundedWriter{limit: 4096, discardOverflow: true}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if probeCtx.Err() != nil {
			return "", probeCtx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.Exited() {
			return "", &gitCommandExitError{
				code:   exitErr.ExitCode(),
				stderr: strings.TrimSpace(stderr.buf.String()),
				err:    err,
			}
		}
		return "", err
	}
	if stdout.over {
		return "", errors.New("collector: git probe output exceeds limit")
	}
	return strings.TrimSpace(stdout.buf.String()), nil
}

func sanitizedGitEnv() []string {
	filtered := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		switch {
		case upper == "GIT_DIR",
			upper == "GIT_WORK_TREE",
			upper == "GIT_INDEX_FILE",
			upper == "GIT_COMMON_DIR",
			upper == "GIT_OBJECT_DIRECTORY",
			upper == "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			upper == "GIT_OPTIONAL_LOCKS",
			upper == "LC_ALL",
			upper == "LC_MESSAGES",
			upper == "LANG",
			upper == "LANGUAGE",
			strings.HasPrefix(upper, "GIT_CONFIG"):
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	return filtered
}

func dirFileID(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	return sourceFileID(file, info)
}

// normalizeRemoteURL makes enrolled and discovered remotes comparable while
// preserving case-sensitive repository path segments. Only scheme and host are
// lowercased; trailing slashes and a trailing .git suffix are stripped.
func normalizeRemoteURL(raw string) string {
	remote := strings.TrimSpace(raw)
	if remote == "" {
		return ""
	}
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err == nil && parsed.Host != "" {
			parsed.Scheme = strings.ToLower(parsed.Scheme)
			parsed.Host = strings.ToLower(parsed.Host)
			parsed.Path = trimRemoteSuffix(parsed.Path)
			return parsed.String()
		}
	}
	// SCP-style git@Host:Org/Repo.git
	if colon := strings.IndexByte(remote, ':'); colon > 0 && !strings.Contains(remote[:colon], "/") {
		hostPart := remote[:colon]
		pathPart := trimRemoteSuffix(remote[colon+1:])
		if at := strings.IndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[:at+1] + strings.ToLower(hostPart[at+1:])
		} else {
			hostPart = strings.ToLower(hostPart)
		}
		return hostPart + ":" + pathPart
	}
	return trimRemoteSuffix(remote)
}

func trimRemoteSuffix(path string) string {
	trimmed := strings.TrimRight(path, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	return strings.TrimRight(trimmed, "/")
}

var (
	_ SourceAuthority            = (*EnrolledAuthority)(nil)
	_ OutboxAuthority            = (*EnrolledAuthority)(nil)
	_ OutboxVerdictAuthority     = (*EnrolledAuthority)(nil)
	_ OutboxRediscoveryAuthority = (*EnrolledAuthority)(nil)
)
