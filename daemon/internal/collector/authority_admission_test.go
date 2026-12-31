package collector

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

const originURL = "https://git.example.com/Team/Repo"

// checkout is a repository with an origin remote.
func checkout(t testing.TB, origin string) gitrepo.Repo {
	t.Helper()
	repo := gitrepo.New(t)
	repo.Git(t, "remote", "add", "origin", origin)
	return repo
}

func enrolled(t testing.TB, repos []Repository, managed ...ManagedWorktree) *EnrolledAuthority {
	t.Helper()
	authority, err := NewEnrolledAuthority(repos, managed)
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

var teamRepo = []Repository{{Slug: "team/repo", OriginURL: originURL}}

func sourceIn(dir string) SourceRef {
	return SourceRef{Kind: "claude_code", SourceID: "claude_code:s", NativeSessionID: "s", CWD: dir}
}

func authorize(t testing.TB, authority SourceAuthority, ref SourceRef) (Authorization, bool) {
	t.Helper()
	auth, ok, err := authority.Authorize(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return auth, ok
}

func launched(t testing.TB, runID, path string) ManagedWorktree {
	t.Helper()
	worktree, err := NewLaunchedManagedWorktree(context.Background(), ManagedWorktree{
		RunID: runID, RepositorySlug: "team/repo", Path: path, HarnessKind: "claude_code", NativeSessionID: "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	return worktree
}

// replace swaps the directory at repo for another checkout of the same remote.
func replace(t testing.TB, repo gitrepo.Repo) {
	t.Helper()
	other := checkout(t, originURL)
	if err := os.Rename(repo.Dir, repo.Dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other.Dir, repo.Dir); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyCheckoutsOfAnEnrolledRemoteAreBound(t *testing.T) {
	t.Parallel()
	authority := enrolled(t, teamRepo)
	for name, tc := range map[string]struct {
		dir   func(*testing.T) string
		bound bool
	}{
		"same remote":               {func(t *testing.T) string { return checkout(t, originURL).Dir }, true},
		"host case and .git suffix": {func(t *testing.T) string { return checkout(t, "https://GIT.EXAMPLE.COM/Team/Repo.git/").Dir }, true},
		"path case differs":         {func(t *testing.T) string { return checkout(t, "https://git.example.com/team/repo").Dir }, false},
		"rewritten by insteadOf": {func(t *testing.T) string {
			repo := checkout(t, "mirror:Team/Repo")
			repo.Git(t, "config", "url.https://git.example.com/.insteadOf", "mirror:")
			return repo.Dir
		}, false},
		"no remote": {func(t *testing.T) string { return gitrepo.New(t).Dir }, false},
		"fake .git/config": {func(t *testing.T) string {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, ".git", "config"), "[remote \"origin\"]\n\turl = "+originURL+"\n")
			return dir
		}, false},
		"missing directory": {func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			auth, ok := authorize(t, authority, sourceIn(tc.dir(t)))
			if ok != tc.bound {
				t.Fatalf("bound = %v", ok)
			}
			if ok && (auth.Origin != OriginLocalAdhoc || auth.RepositorySlug != "team/repo") {
				t.Fatalf("authorization = %+v", auth)
			}
		})
	}
}

func TestBindingIsCarriedIntoUploadedBatches(t *testing.T) {
	t.Parallel()
	repo := checkout(t, originURL)
	ref := newSource(t, "s", user("one"))
	ref.CWD = repo.Dir
	r := newRig(t, ref)
	r.sync(func(o *EngineOptions) { o.Authority = enrolled(t, teamRepo) })
	session := request(t, r.uploader.acked[0]).Sessions[0]
	if session.RepositorySlug != "team/repo" || session.Origin != OriginLocalAdhoc {
		t.Fatalf("session = %+v", session)
	}
}

func TestManagedRunsNeedTheirLaunchTimePhysicalIdentity(t *testing.T) {
	t.Parallel()
	repo, elsewhere := checkout(t, originURL), checkout(t, originURL)
	managed := launched(t, "run-1", repo.Dir)
	if !managed.Identity.Complete() {
		t.Fatal("launch did not capture the identity")
	}
	auth, ok := authorize(t, enrolled(t, teamRepo, managed), sourceIn(repo.Dir))
	if !ok || auth.Origin != OriginSymmetryRun || auth.RunID != "run-1" {
		t.Fatalf("managed admission: %+v %v", auth, ok)
	}
	// A claimed session found in another checkout is not downgraded to ad-hoc.
	if auth, ok := authorize(t, enrolled(t, teamRepo, managed), sourceIn(elsewhere.Dir)); ok {
		t.Fatalf("claimed session admitted elsewhere: %+v", auth)
	}

	pinned := []Repository{{Slug: "team/repo", OriginURL: originURL, WorktreeRoot: elsewhere.Dir}}
	zero := managed
	zero.Identity = PhysicalIdentity{}
	for name, tc := range map[string]struct {
		repos   []Repository
		managed ManagedWorktree
	}{
		"zero identity":        {teamRepo, zero},
		"outside the root pin": {pinned, managed},
	} {
		if _, err := NewEnrolledAuthority(tc.repos, []ManagedWorktree{tc.managed}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, ok := authorize(t, enrolled(t, pinned), sourceIn(repo.Dir)); ok {
		t.Error("ad-hoc admission ignored the root pin")
	}

	replace(t, repo)
	if _, err := NewEnrolledAuthority(teamRepo, []ManagedWorktree{managed}); err == nil {
		t.Error("replaced directory accepted")
	}
}

func TestStaleLaunchCandidateDoesNotShadowAValidOne(t *testing.T) {
	t.Parallel()
	removed, live := checkout(t, originURL), checkout(t, originURL)
	stale, valid := launched(t, "stale", removed.Dir), launched(t, "valid", live.Dir)
	if err := os.RemoveAll(removed.Dir); err != nil {
		t.Fatal(err)
	}
	authority := enrolled(t, teamRepo)
	authority.SetManagedLookup(func(context.Context, string, string, string) ([]ManagedWorktree, error) {
		return []ManagedWorktree{stale, valid}, nil
	})
	auth, ok := authorize(t, authority, sourceIn(live.Dir))
	if !ok || auth.RunID != "valid" {
		t.Fatalf("authorization = %+v %v", auth, ok)
	}
	verdict, err := authority.VerifyOutbox(context.Background(), outboxRef(sourceIn(live.Dir), auth))
	if err != nil || verdict != OutboxAuthAllowed {
		t.Fatalf("replay verdict %v %v", verdict, err)
	}
}
