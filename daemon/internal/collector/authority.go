package collector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Repository is one enrolled team repository. WorktreeRoot optionally pins the
// only checkout of it this daemon may collect from.
type Repository struct {
	Slug         string
	OriginURL    string
	WorktreeRoot string
}

// ManagedWorktree is one daemon-launched run worktree. Its enrollment is the
// trusted run/session association for symmetry_run origins.
type ManagedWorktree struct {
	RunID          string
	RepositorySlug string
	Path           string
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
	for _, worktree := range managed {
		path, ok := resolveExistingDir(worktree.Path)
		if !ok || strings.TrimSpace(worktree.RunID) == "" || strings.TrimSpace(worktree.RepositorySlug) == "" {
			return nil, fmt.Errorf("%w: managed worktree %q", ErrAuthorityConfig, worktree.RunID)
		}
		slug := strings.TrimSpace(worktree.RepositorySlug)
		if _, ok := authority.repository(slug); !ok {
			return nil, fmt.Errorf("%w: managed worktree %q names unenrolled repository %q", ErrAuthorityConfig, worktree.RunID, slug)
		}
		authority.managed = append(authority.managed, ManagedWorktree{
			RunID: strings.TrimSpace(worktree.RunID), RepositorySlug: slug, Path: path,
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
	worktree, remote, ok := gitWorktreeBinding(cwd)
	if !ok {
		return Authorization{}, false, nil
	}
	for _, managed := range a.managed {
		if !sameDirectory(managed.Path, worktree) {
			continue
		}
		repo, ok := a.repository(managed.RepositorySlug)
		if !ok || repo.OriginURL != remote {
			return Authorization{}, false, nil
		}
		return Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: repo.Slug, RunID: managed.RunID, WorktreeRoot: worktree,
		}, true, nil
	}
	for _, repo := range a.repos {
		if repo.OriginURL != remote {
			continue
		}
		if repo.WorktreeRoot != "" && !sameDirectory(repo.WorktreeRoot, worktree) {
			continue
		}
		return Authorization{Origin: OriginLocalAdhoc, RepositorySlug: repo.Slug, WorktreeRoot: worktree}, true, nil
	}
	return Authorization{}, false, nil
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
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return "", false
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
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

// gitWorktreeBinding walks up from dir to the worktree root and returns its
// resolved path plus the normalized origin remote read from the repository
// config. A linked-worktree .git file resolves to the shared config.
func gitWorktreeBinding(dir string) (string, string, bool) {
	current := dir
	for range 64 {
		gitPath := filepath.Join(current, ".git")
		if info, err := os.Stat(gitPath); err == nil {
			configs := make([]string, 0, 3)
			if info.IsDir() {
				configs = append(configs, filepath.Join(gitPath, "config"))
			} else if gitDir, ok := readGitDirFile(gitPath); ok {
				configs = append(configs,
					filepath.Join(gitDir, "config"),
					filepath.Join(gitDir, "..", "config"),
					filepath.Join(gitDir, "..", "..", "config"),
				)
			}
			for _, config := range configs {
				if remote, ok := readOriginRemote(config); ok {
					root, err := filepath.EvalSymlinks(current)
					if err != nil {
						return "", "", false
					}
					return root, remote, true
				}
			}
			return "", "", false
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", "", false
		}
		current = parent
	}
	return "", "", false
}

func readGitDirFile(path string) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > 4<<10 {
		return "", false
	}
	line := strings.TrimSpace(string(raw))
	rest, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", false
	}
	gitDir := strings.TrimSpace(rest)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(filepath.Dir(path), gitDir)
	}
	resolved, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		return "", false
	}
	return resolved, true
}

func readOriginRemote(configPath string) (string, bool) {
	raw, err := os.ReadFile(configPath)
	if err != nil || len(raw) > 1<<20 {
		return "", false
	}
	inOrigin := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inOrigin = trimmed == `[remote "origin"]`
			continue
		}
		if !inOrigin {
			continue
		}
		key, value, ok := strings.Cut(trimmed, "=")
		if ok && strings.TrimSpace(key) == "url" {
			if remote := normalizeRemoteURL(value); remote != "" {
				return remote, true
			}
		}
	}
	return "", false
}

// normalizeRemoteURL makes enrolled and discovered remotes comparable.
func normalizeRemoteURL(raw string) string {
	remote := strings.TrimSpace(raw)
	remote = strings.TrimSuffix(remote, "/")
	remote = strings.TrimSuffix(remote, ".git")
	return strings.ToLower(remote)
}

var _ SourceAuthority = (*EnrolledAuthority)(nil)
