package collector

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func outboxRef(ref SourceRef, auth Authorization) OutboxAuthRef {
	return OutboxAuthRef{
		Kind: ref.Kind, NativeSessionID: ref.NativeSessionID, AuthFingerprint: auth.AuthFingerprint,
		EnrollmentDigest: auth.EnrollmentDigest, Binding: auth.binding(),
	}
}

type replayFixture struct {
	repo  gitrepo.Repo
	ref   SourceRef
	stage OutboxAuthRef
}

// admit stages a binding for a fresh checkout, then returns its descriptor. A
// cold restart is a new authority that never saw the checkout.
func admit(t *testing.T, repos func(dir string) []Repository) replayFixture {
	t.Helper()
	repo := checkout(t, originURL)
	if err := os.Mkdir(filepath.Join(repo.Dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	ref := sourceIn(filepath.Join(repo.Dir, "sub"))
	auth, ok := authorize(t, enrolled(t, repos(repo.Dir)), ref)
	if !ok {
		t.Fatal("not admitted")
	}
	return replayFixture{repo, ref, outboxRef(ref, auth)}
}

func unpinned(string) []Repository { return teamRepo }

func pinnedTo(dir string) []Repository {
	return []Repository{{Slug: "team/repo", OriginURL: originURL, WorktreeRoot: dir}}
}

func TestReplayReverifiesTheStagedBinding(t *testing.T) {
	t.Parallel()
	reslugged := []Repository{{Slug: "team/new", OriginURL: originURL}}
	moved := []Repository{{Slug: "team/repo", OriginURL: "https://git.example.com/Team/Other"}}
	for name, tc := range map[string]struct {
		mutate func(*testing.T, replayFixture)
		repos  func(dir string) []Repository // enrollment after the restart
		// direct is the verdict from the descriptor alone; found is the verdict
		// once discovery has rediscovered the source.
		direct, found OutboxAuthVerdict
		// pinned admits under a root pin and builds the restarted authority
		// before the mutation, while the root still exists.
		pinned bool
	}{
		"intact pinned checkout":   {pinned: true, repos: pinnedTo, direct: OutboxAuthAllowed, found: OutboxAuthAllowed},
		"intact unpinned checkout": {repos: unpinned, direct: OutboxAuthProofMissing, found: OutboxAuthAllowed},
		"unenrolled, CWD gone": {
			mutate: func(t *testing.T, f replayFixture) { removeAll(t, f.repo.Dir) },
			repos:  func(string) []Repository { return []Repository{{Slug: "other/x", OriginURL: originURL}} },
		},
		"re-slugged, CWD gone": {
			mutate: func(t *testing.T, f replayFixture) { removeAll(t, f.repo.Dir) },
			repos:  func(string) []Repository { return reslugged },
		},
		"re-enrolled with another remote": {repos: func(string) []Repository { return moved }},
		"origin changed, pinned": {
			mutate: func(t *testing.T, f replayFixture) {
				f.repo.Git(t, "remote", "set-url", "origin", "https://git.example.com/Team/Fork")
			},
			repos: pinnedTo, pinned: true,
		},
		"origin changed, unpinned": {
			mutate: func(t *testing.T, f replayFixture) {
				f.repo.Git(t, "remote", "set-url", "origin", "https://git.example.com/Team/Fork")
			},
			repos: unpinned, direct: OutboxAuthProofMissing,
		},
		"checkout removed, pinned": {
			mutate: func(t *testing.T, f replayFixture) {
				if err := os.Rename(f.repo.Dir, f.repo.Dir+".moved"); err != nil {
					t.Fatal(err)
				}
			},
			repos: pinnedTo, pinned: true,
		},
		"checkout replaced, unpinned": {
			mutate: func(t *testing.T, f replayFixture) {
				replace(t, f.repo)
				if err := os.Mkdir(f.ref.CWD, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			repos: unpinned, direct: OutboxAuthProofMissing,
		},
		"recorded subdirectory missing": {
			mutate: func(t *testing.T, f replayFixture) { removeAll(t, f.ref.CWD) },
			repos:  unpinned, direct: OutboxAuthProofMissing, found: OutboxAuthProofMissing,
		},
		"no longer a repository": {
			mutate: func(t *testing.T, f replayFixture) { removeAll(t, filepath.Join(f.repo.Dir, ".git")) },
			repos:  unpinned, direct: OutboxAuthProofMissing,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			admission := unpinned
			if tc.pinned {
				admission = pinnedTo
			}
			fixture := admit(t, admission)
			var authority *EnrolledAuthority
			if tc.pinned {
				authority = enrolled(t, tc.repos(fixture.repo.Dir))
			}
			if tc.mutate != nil {
				tc.mutate(t, fixture)
			}
			if authority == nil {
				authority = enrolled(t, tc.repos(fixture.repo.Dir))
			}
			ctx := context.Background()
			direct, err := authority.VerifyOutbox(ctx, fixture.stage)
			if err != nil || direct != tc.direct {
				t.Fatalf("VerifyOutbox = %v %v, want %v", direct, err, tc.direct)
			}
			found, err := authority.VerifyUnpinnedRediscovery(ctx, fixture.ref, fixture.stage)
			if err != nil || found != tc.found {
				t.Fatalf("rediscovery = %v %v, want %v", found, err, tc.found)
			}
			if found == OutboxAuthAllowed {
				if again, _ := authority.VerifyOutbox(ctx, fixture.stage); again != OutboxAuthAllowed {
					t.Fatalf("rediscovery did not re-establish the binding: %v", again)
				}
			}
		})
	}
}

func removeAll(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

func TestColdRestartReplaysIntactStagesAndDiscardsRevokedOnes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		repos []Repository
		sent  int
	}{
		"same enrollment": {teamRepo, 1},
		"re-slugged":      {[]Repository{{Slug: "team/new", OriginURL: originURL}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			repo := checkout(t, originURL)
			ref := newSource(t, "s", user("one"))
			ref.CWD = repo.Dir
			r := newRig(t, ref)
			first := enrolled(t, teamRepo)
			if err := r.engine(func(o *EngineOptions) { o.Authority = first }).DiscoverAndStage(ctx); err != nil {
				t.Fatal(err)
			}
			staged, _ := r.stage(ref.SourceID)

			restarted := enrolled(t, tc.repos)
			with := func(o *EngineOptions) { o.Authority = restarted }
			// Without rediscovery there is no live proof, so nothing is sent.
			if err := r.engine(with).Flush(ctx); err != nil || r.uploader.attemptCount() != 0 {
				t.Fatalf("flush before rediscovery: %v, %d uploads", err, r.uploader.attemptCount())
			}
			r.sync(with)
			replayed := 0
			for _, batch := range r.uploader.acked {
				if batch.BatchID == staged.Batches[0].BatchID {
					replayed++
				}
			}
			if replayed != tc.sent {
				t.Fatalf("staged batch sent %d times, want %d", replayed, tc.sent)
			}
			if _, pending := r.stage(ref.SourceID); pending {
				t.Fatal("stage left pending")
			}
		})
	}
}

func TestManagedClaimSupersedesAStagedAdHocBinding(t *testing.T) {
	t.Parallel()
	fixture := admit(t, unpinned)
	authority := enrolled(t, teamRepo)
	claim := launched(t, "run-1", fixture.repo.Dir)
	authority.SetManagedLookup(func(context.Context, string, string, string) ([]ManagedWorktree, error) {
		return []ManagedWorktree{claim}, nil
	})
	verdict, err := authority.VerifyOutbox(context.Background(), fixture.stage)
	if err != nil || verdict != OutboxAuthRevoked {
		t.Fatalf("verdict = %v %v", verdict, err)
	}
}

func TestOnlyACleanGitVerdictCountsAsNegative(t *testing.T) {
	t.Parallel()
	exit := func(code int, stderr string) error {
		return &gitCommandExitError{code: code, stderr: stderr, err: errors.New("exit")}
	}
	for name, tc := range map[string]struct {
		err      error
		negative bool
	}{
		"not a repository":     {exit(128, "fatal: not a git repository (or any parent)"), true},
		"bare repository":      {exit(128, "warning: x\nfatal: this operation must be run in a work tree"), true},
		"timeout":              {context.DeadlineExceeded, false},
		"cancelled":            {context.Canceled, false},
		"cannot change to":     {exit(128, "fatal: cannot change to '/w': No such file or directory"), false},
		"path quotes the text": {exit(128, "fatal: cannot change to '/w/not a git repository': denied"), false},
		"other exit code":      {exit(1, "fatal: not a git repository"), false},
		"exec failure":         {errors.New("exec: git not found"), false},
	} {
		got := isGitNegativeDiagnostic(tc.err, 128, "fatal: not a git repository", "fatal: this operation must be run in a work tree")
		if got != tc.negative {
			t.Errorf("%s: negative = %v", name, got)
		}
	}
}

// Replaces the git seam, so not parallel.
func TestProofMissingRetainsTheStageAndItsExactBytes(t *testing.T) {
	ctx := context.Background()
	repo := checkout(t, originURL)
	ref := newSource(t, "s", user("one"))
	ref.CWD = repo.Dir
	r := newRig(t, ref)
	authority := enrolled(t, teamRepo)
	with := func(o *EngineOptions) { o.Authority = authority }
	r.uploader.fail = failWith(ErrUploadOutcomeUncertain)
	if err := r.engine(with).Sync(ctx); err == nil {
		t.Fatal("expected a lost ACK")
	}
	before, _ := r.stage(ref.SourceID)
	appendLines(t, ref.Path, user("two"))

	git := runGitReadOnlyFn
	t.Cleanup(func() { runGitReadOnlyFn = git })
	runGitReadOnlyFn = func(context.Context, string, ...string) (string, error) { return "", context.DeadlineExceeded }
	r.uploader.fail = nil
	parsed := len(r.provider.parsedSources())
	err := r.engine(with).Sync(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Sync under a failing probe: %v", err)
	}
	after, ok := r.stage(ref.SourceID)
	if !ok || after.StageID != before.StageID || r.uploader.attemptCount() != 1 || len(r.provider.parsedSources()) != parsed {
		t.Fatalf("pending=%v uploads=%d", ok, r.uploader.attemptCount())
	}

	runGitReadOnlyFn = git
	r.sync(with)
	if !bytes.Equal(r.uploader.acked[0].Payload, before.Batches[0].Payload) {
		t.Fatal("recovered replay changed the batch")
	}
}

type deniesEverything struct{ *switchableAuthority }

func (deniesEverything) VerifyOutbox(context.Context, OutboxAuthRef) (OutboxAuthVerdict, error) {
	return OutboxAuthRevoked, errors.New("must not be asked")
}

func TestUnboundStageReplaysWithoutAskingTheAuthority(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	batch := small(t)
	stage := OutboxStage{SourceID: "s", StageID: "id", Cursor: at("s", 1), Batches: []EncodedBatch{batch}}
	if err := r.store.StageOutbox(context.Background(), stage, 0, nil); err != nil {
		t.Fatal(err)
	}
	engine := r.engine(func(o *EngineOptions) { o.Authority = deniesEverything{r.auth} })
	if err := engine.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.uploader.acked) != 1 {
		t.Fatal("unbound stage not replayed")
	}
}
