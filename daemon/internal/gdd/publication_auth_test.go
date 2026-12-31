package gdd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPublishRequiresVerifiedCredentialsBeforeAnySideEffect(t *testing.T) {
	t.Parallel()
	tests := map[string]func(t *testing.T, req *PublicationRequest){
		"no credentials":           func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials = nil },
		"instance not enrolled":    func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.EnrolledAutomationInstance = false },
		"custody not verified":     func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.ControlVerifiedCustody = false },
		"no principal":             func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.Principal = "" },
		"no auth mechanism":        func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.FrozenToken = "" },
		"other attested principal": func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.AttestedPrincipal = "someone" },
		"other attested provider": func(_ *testing.T, r *PublicationRequest) {
			r.IsolatedCredentials.AttestedProvider = ProviderAzureDevOps
		},
		"other configured provider": func(_ *testing.T, r *PublicationRequest) { r.IsolatedCredentials.Provider = ProviderAzureDevOps },
		"other expected author":     func(_ *testing.T, r *PublicationRequest) { r.ExpectedAuthor = "someone" },
		"remote of another repository": func(_ *testing.T, r *PublicationRequest) {
			r.IsolatedCredentials.RemoteURL = "https://github.com/acme/other.git"
		},
		"token file inside the work dir": func(t *testing.T, r *PublicationRequest) {
			path := filepath.Join(r.WorkDir, "token")
			if err := os.WriteFile(path, []byte("t"), 0o600); err != nil {
				t.Fatal(err)
			}
			r.IsolatedCredentials.FrozenToken, r.IsolatedCredentials.TokenFilePath = "", path
		},
		"shared account without a grant": func(_ *testing.T, r *PublicationRequest) { r.CredentialProfile = CredentialSharedPersonal },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			git, github := &fakeGit{}, newFakeGitHub()
			req := publicationRequest(t)
			change(t, &req)
			// Refusal happens before the journal is needed, so a claim would be visible.
			journal := &countingJournal{}
			result, err := publish(t, Publisher{Runner: git, Provider: github.provider(), Journal: journal}, req)
			if err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, result, StateFailed, "human_confirmation_required")
			if len(git.calls) != 0 || github.requests != 0 || journal.calls != 0 {
				t.Fatalf("side effects: git %d, provider %d, journal %d", len(git.calls), github.requests, journal.calls)
			}
		})
	}
}

func humanGrant(req PublicationRequest) *HumanConfirmationGrant {
	return &HumanConfirmationGrant{
		GrantID: "grant-1", GrantedBy: "operator", TaskID: req.TaskID, ActionKey: req.ActionKey,
		Provider: req.Provider, DestinationRepo: req.DestinationRepo(), TargetBranch: req.BaseBranch,
	}
}

func TestHumanGrantIsBoundToTheExactPublication(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(g *HumanConfirmationGrant)
		remote string
		want   bool
	}{
		{name: "https remote", remote: githubRemote, want: true},
		{name: "scp remote", remote: "git@github.com:acme/widgets.git", want: true},
		{name: "ssh remote", remote: "ssh://git@github.com/acme/widgets", want: true},
		{name: "unresolved alias", remote: "origin"},
		{name: "plain http", remote: "http://github.com/acme/widgets.git"},
		{name: "another host", remote: "https://github.example/acme/widgets.git"},
		{name: "another repository", remote: "https://github.com/acme/other.git"},
		{name: "no grant id", change: func(g *HumanConfirmationGrant) { g.GrantID = "" }, remote: githubRemote},
		{name: "no grantor", change: func(g *HumanConfirmationGrant) { g.GrantedBy = "" }, remote: githubRemote},
		{name: "another task", change: func(g *HumanConfirmationGrant) { g.TaskID = "other" }, remote: githubRemote},
		{name: "another action", change: func(g *HumanConfirmationGrant) { g.ActionKey = "other-action" }, remote: githubRemote},
		{name: "another provider", change: func(g *HumanConfirmationGrant) { g.Provider = ProviderAzureDevOps }, remote: githubRemote},
		{name: "another granted repo", change: func(g *HumanConfirmationGrant) { g.DestinationRepo = "acme/other" }, remote: githubRemote},
		{name: "another target branch", change: func(g *HumanConfirmationGrant) { g.TargetBranch = "release" }, remote: githubRemote},
	}
	req := publicationRequest(t)
	for _, test := range tests {
		grant := humanGrant(req)
		if test.change != nil {
			test.change(grant)
		}
		if got := grant.Matches(req, test.remote); got != test.want {
			t.Errorf("%s: Matches = %v, want %v", test.name, got, test.want)
		}
	}

	azure := Scope{Organization: "acme", Project: "platform", RepositoryID: "repo-1"}
	for remote, want := range map[string]bool{
		azureRemote: true,
		"ssh://git@ssh.dev.azure.com/v3/acme/platform/repo-1": true,
		"https://acme.visualstudio.com/platform/_git/repo-1":  true,
		"https://dev.azure.com/other/platform/_git/repo-1":    false,
		"https://other.visualstudio.com/platform/_git/repo-1": false,
	} {
		if got := RemoteURLMatchesDestination(ProviderAzureDevOps, azure, remote); got != want {
			t.Errorf("azure remote %s: %v, want %v", remote, got, want)
		}
	}
}
