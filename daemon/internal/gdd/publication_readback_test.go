package gdd

import (
	"errors"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestPublishSucceedsOnlyWhenLivePullRequestAndBranchHoldTheSubject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		live, branch   string
		state, outcome string
		err            error
	}{
		{name: "both match", live: subjectOID, branch: subjectOID, state: StateSucceeded, outcome: "created"},
		{name: "pull request head drifted", live: movedOID, branch: subjectOID, state: StateFailed, outcome: "remote_head_mismatch", err: ErrHeadMismatch},
		{name: "branch moved under a stale pull request", live: subjectOID, branch: movedOID, state: StateFailed, outcome: "remote_head_mismatch", err: ErrHeadMismatch},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			github := newFakeGitHub()
			github.live.sha, github.branchSHA = test.live, test.branch
			result, err := publish(t, Publisher{Runner: &fakeGit{}, Provider: github.provider(), Journal: statetest.Open(t)}, publicationRequest(t))
			if !errors.Is(err, test.err) {
				t.Fatalf("err = %v", err)
			}
			requireOutcome(t, result, test.state, test.outcome)
		})
	}
}

func TestCreatedPullRequestMustBeTheRequestedOne(t *testing.T) {
	t.Parallel()
	tests := map[string]func(p *fakePull){
		"another repository":    func(p *fakePull) { p.repo = "acme/other" },
		"another source branch": func(p *fakePull) { p.head = "other" },
		"another base branch":   func(p *fakePull) { p.base = "release" },
		"no action marker":      func(p *fakePull) { p.body = "Body" },
		"another author":        func(p *fakePull) { p.author = "someone" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			github := newFakeGitHub()
			change(&github.created)
			result, err := publish(t, Publisher{Runner: &fakeGit{}, Provider: github.provider(), Journal: statetest.Open(t)}, publicationRequest(t))
			if !errors.Is(err, ErrHeadMismatch) {
				t.Fatalf("err = %v", err)
			}
			requireOutcome(t, result, StateFailed, "rejected")
		})
	}
}

func TestReadbackRecoveryReportsMergedApartFromClosedWithoutWriting(t *testing.T) {
	t.Parallel()
	for name, merged := range map[string]bool{"merged": true, "closed": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			git, github := &fakeGit{}, newFakeGitHub()
			pull := requestedPull()
			pull.state, pull.merged = "closed", merged
			github.existing, github.live = []fakePull{pull}, pull
			req := publicationRequest(t)
			req.AdmissionDisposition = DispositionReplayReadbackOnly

			// Recovery writes nothing, so it needs no journal.
			result, err := publish(t, Publisher{Runner: git, Provider: github.provider()}, req)
			if err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, result, StateAlreadyIssued, "found")
			if result.Receipt["pr_state"] != name || len(git.calls) != 0 || github.posts != 0 {
				t.Fatalf("receipt %v, git %d, creates %d", result.Receipt, len(git.calls), github.posts)
			}
		})
	}
}

func TestAzureVerifiesTheSourceRefAndRejectsForkPullRequests(t *testing.T) {
	t.Parallel()
	for name, fork := range map[string]bool{"same repository": false, "fork": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pull := requestedPull()
			pull.repo, pull.state = "repo-1", "active"
			azure := &fakeAzure{created: pull, live: pull, principal: botLogin}
			azure.live.fork = fork
			result, err := publish(t, Publisher{Runner: &fakeGit{}, Provider: azure.provider(), Journal: statetest.Open(t)}, azurePublicationRequest(t))
			if fork {
				if !errors.Is(err, ErrForkPRUnsupported) || result.State != StateFailed {
					t.Fatalf("result = %+v, err = %v", result, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, result, StateSucceeded, "created")
			if want := []string{"heads/symmetry/task-1"}; !slices.Equal(azure.refFilters, want) {
				t.Fatalf("ref filters = %q, want %q", azure.refFilters, want)
			}
		})
	}
}

func TestAzureGUIDActorIsTheSameOnCreateAndReadback(t *testing.T) {
	t.Parallel()
	const guid = "6f9b9af3-6b1a-4f1e-8a7e-1f0d9c0a1b2c"
	pull := requestedPull()
	pull.repo, pull.state, pull.author, pull.authorID = "repo-1", "active", "bot@acme.example", guid
	azure := &fakeAzure{created: pull, live: pull, principal: guid}
	publisher := Publisher{Runner: &fakeGit{}, Provider: azure.provider(), Journal: statetest.Open(t)}
	req := azurePublicationRequest(t)
	req.ExpectedAuthor = guid
	req.IsolatedCredentials.Principal = guid

	created, err := publish(t, publisher, req)
	if err != nil {
		t.Fatal(err)
	}
	azure.existing = []fakePull{pull}
	req.AdmissionDisposition = DispositionReplayReadbackOnly
	readback, err := publish(t, publisher, req)
	if err != nil {
		t.Fatal(err)
	}
	if created.Receipt["actor"] != guid || readback.Receipt["actor"] != guid {
		t.Fatalf("actors: create %v, readback %v", created.Receipt["actor"], readback.Receipt["actor"])
	}
}
