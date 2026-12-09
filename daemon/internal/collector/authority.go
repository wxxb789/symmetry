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
// local path used only for scope proof and is never uploaded.
type Authorization struct {
	Origin         Origin
	RepositorySlug string
	RunID          string
	WorktreeRoot   string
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
			entry.WorktreeRoot = root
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
		if pinnedID != (PhysicalIdentity{}) {
			if !pinnedID.Complete() || !pinnedID.Equal(liveID) {
				return nil, fmt.Errorf("%w: managed worktree %q physical identity mismatch (replaced checkout)", ErrAuthorityConfig, worktree.RunID)
			}
		} else {
			pinnedID = liveID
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
		return Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: repo.Slug, RunID: managed.RunID, WorktreeRoot: probe.toplevel,
		}, true, nil
	}
	for _, repo := range a.repos {
		if repo.OriginURL != probe.originRemote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, probe.toplevel) {
			continue
		}
		return Authorization{Origin: OriginLocalAdhoc, RepositorySlug: repo.Slug, WorktreeRoot: probe.toplevel}, true, nil
	}
	return Authorization{}, false, nil
}

func (a *EnrolledAuthority) AuthorizeOutbox(ctx context.Context, ref OutboxAuthRef) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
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
			return true, nil
		}
		return false, nil
	case OriginLocalAdhoc:
		if repo.WorktreeRoot != "" {
			if ref.CWD == "" {
				return false, nil
			}
			// Do not trust lexical path prefix on a missing/unresolvable CWD
			// when a repository is pinned to a specific checkout root; if the
			// pinned root itself still exists, a missing CWD cannot be proven
			// to remain inside it without symlink/rename resolution.
			cleanRoot := strings.TrimRight(strings.ReplaceAll(repo.WorktreeRoot, "\\", "/"), "/")
			cleanCWD := strings.TrimRight(strings.ReplaceAll(ref.CWD, "\\", "/"), "/")
			if cleanCWD != cleanRoot && !strings.HasPrefix(cleanCWD, cleanRoot+"/") {
				return false, nil
			}
			if strings.Contains(cleanCWD, "/..") || strings.HasSuffix(cleanCWD, "/..") {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, nil
	}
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
