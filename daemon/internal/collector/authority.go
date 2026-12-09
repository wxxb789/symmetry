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
	Origin          Origin
	RepositorySlug  string
	RunID           string
	WorktreeRoot    string
	AuthFingerprint string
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

// AuthorityFunc adapts a function hook, primarily for tests and embedding.
type AuthorityFunc func(ctx context.Context, ref SourceRef) (Authorization, bool, error)

func (f AuthorityFunc) Authorize(ctx context.Context, ref SourceRef) (Authorization, bool, error) {
	return f(ctx, ref)
}

// EnrolledAuthority authorizes sources by their canonical initial cwd, Git
// worktree identity, and origin remote matched against enrolled repositories,
// or by an enrolled managed worktree whose remote matches the enrollment.
type EnrolledAuthority struct {
	repos   []Repository
	managed []ManagedWorktree
}

func NewEnrolledAuthority(repos []Repository, managed []ManagedWorktree) (*EnrolledAuthority, error) {
	authority := &EnrolledAuthority{}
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
	cwd, ok := resolveExistingDir(ref.CWD)
	if !ok {
		return Authorization{}, false, nil
	}
	probe, ok, err := probeGitWorktree(ctx, cwd)
	if err != nil {
		if ctx.Err() != nil {
			return Authorization{}, false, ctx.Err()
		}
		return Authorization{}, false, nil
	}
	if !ok {
		return Authorization{}, false, nil
	}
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
			return Authorization{}, false, nil
		}
		repo, ok := a.repository(managed.RepositorySlug)
		if !ok || repo.OriginURL != probe.originRemote {
			return Authorization{}, false, nil
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			return Authorization{}, false, nil
		}
		fp := managedAuthFingerprint(repo, managed)
		return Authorization{
			Origin:          OriginSymmetryRun,
			RepositorySlug:  repo.Slug,
			RunID:           managed.RunID,
			WorktreeRoot:    probe.toplevel,
			AuthFingerprint: fp,
		}, true, nil
	}
	for _, repo := range a.repos {
		if repo.OriginURL != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
		}
		fp := adHocAuthFingerprint(repo)
		return Authorization{
			Origin:          OriginLocalAdhoc,
			RepositorySlug:  repo.Slug,
			WorktreeRoot:    probe.toplevel,
			AuthFingerprint: fp,
		}, true, nil
	}
	return Authorization{}, false, nil
}

func (a *EnrolledAuthority) AuthorizeOutbox(ctx context.Context, ref OutboxAuthRef) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !isHexSHA256(ref.AuthFingerprint) {
		return false, nil
	}
	repo, ok := a.repository(ref.Binding.RepositorySlug)
	if !ok {
		return false, nil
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
			if _, exists := resolveExistingDir(managed.Path); exists {
				probe, ok, err := probeGitWorktree(ctx, managed.Path)
				if err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					return false, nil
				}
				if !ok || !managed.matchesWorktree(probe) || probe.originRemote != repo.OriginURL {
					return false, nil
				}
			}
			return true, nil
		}
		return false, nil
	case OriginLocalAdhoc:
		if adHocAuthFingerprint(repo) != ref.AuthFingerprint {
			return false, nil
		}
		if repo.WorktreeRoot != "" {
			// Re-verify the pinned root physical identity on disk; if the pinned
			// root was replaced or vanished, fail closed.
			if _, exists := resolveExistingDir(repo.WorktreeRoot); exists {
				if liveRootID := dirFileID(repo.WorktreeRoot); liveRootID == "" || liveRootID != repo.rootID {
					return false, nil
				}
			} else {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, nil
	}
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

// adHocAuthFingerprint computes an opaque SHA-256 fingerprint binding an
// ad-hoc authorization to its exact enrolled repository slug, normalized
// origin remote URL, and optional pinned worktree root physical identity.
// Re-enrolling the same slug for a different origin URL or replacing the
// pinned root produces a different fingerprint and revokes pending replay.
func adHocAuthFingerprint(repo Repository) string {
	parts := strings.Join([]string{
		"adhoc",
		repo.Slug,
		repo.OriginURL,
		repo.rootID,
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
func probeGitWorktree(ctx context.Context, dir string) (gitWorktreeProbe, bool, error) {
	out, err := runGitReadOnly(ctx, dir,
		"rev-parse", "--path-format=absolute", "--is-inside-work-tree",
		"--show-toplevel", "--git-dir", "--git-common-dir",
	)
	if err != nil {
		return gitWorktreeProbe{}, false, err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 4 || strings.TrimSpace(lines[0]) != "true" {
		return gitWorktreeProbe{}, false, nil
	}
	toplevel, ok := resolveExistingDir(strings.TrimSpace(lines[1]))
	if !ok {
		return gitWorktreeProbe{}, false, nil
	}
	gitDir, ok := resolveExistingDir(strings.TrimSpace(lines[2]))
	if !ok {
		return gitWorktreeProbe{}, false, nil
	}
	gitCommonDir, ok := resolveExistingDir(strings.TrimSpace(lines[3]))
	if !ok {
		return gitWorktreeProbe{}, false, nil
	}
	remoteOut, err := runGitReadOnly(ctx, toplevel, "remote", "get-url", "origin")
	if err != nil {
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

type boundedWriter struct {
	buf   bytes.Buffer
	limit int
	over  bool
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
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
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
			strings.HasPrefix(upper, "GIT_CONFIG"):
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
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
	_ SourceAuthority = (*EnrolledAuthority)(nil)
	_ OutboxAuthority = (*EnrolledAuthority)(nil)
)
