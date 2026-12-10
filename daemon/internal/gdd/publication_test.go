package gdd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const (
	testSubject = "0123456789abcdef0123456789abcdef01234567"
	testOther   = "fedcba9876543210fedcba9876543210fedcba98"
	testTaskID  = "0193ad10-0000-7000-8000-000000000001"
	testAction  = "gdd:stage:publish:7b1e4d90"
)

func isolatedCfg(t *testing.T) *IsolatedCredentialConfig {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "isolated.gitconfig")
	if err := os.WriteFile(cfgPath, []byte("[user]\n\tname = Symmetry Bot\n\temail = bot@acme.com\n"), 0o600); err != nil {
		t.Fatalf("write isolated gitconfig: %v", err)
	}
	return &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		GitConfigPath:              cfgPath,
		CredentialHelper:           "/usr/local/bin/symmetry-cred-helper",
	}
}

func azureIsolatedCfg(t *testing.T) *IsolatedCredentialConfig {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "isolated-azure.gitconfig")
	if err := os.WriteFile(cfgPath, []byte("[user]\n\tname = Symmetry Bot\n\temail = bot@acme.com\n"), 0o600); err != nil {
		t.Fatalf("write isolated azure gitconfig: %v", err)
	}
	return &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://dev.azure.com/acme/core/_git/repo-1",
		GitConfigPath:              cfgPath,
		CredentialHelper:           "/usr/local/bin/symmetry-cred-helper",
	}
}

func request(t *testing.T, provider ProviderKind) PublicationRequest {
	t.Helper()
	req := PublicationRequest{
		TaskID:               testTaskID,
		ActionKey:            testAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             provider,
		Scope: Scope{
			Owner:        "acme",
			Repo:         "widgets",
			Organization: "acme",
			Project:      "core",
			RepositoryID: "repo-1",
		},
		WorkDir:             ".",
		Remote:              "origin",
		Branch:              "symmetry/gdd/0017",
		BaseBranch:          "main",
		SubjectOID:          testSubject,
		Title:               "Goal 0017",
		Body:                "Automated publication.",
		ExpectedAuthor:      "symmetry-bot",
		CredentialProfile:   CredentialIsolated,
		IsolatedCredentials: isolatedCfg(t),
	}
	if provider == ProviderAzureDevOps {
		req.IsolatedCredentials = azureIsolatedCfg(t)
	}
	return req
}

func lsRemoteAwareRunner(t *testing.T, expectedURL string) *scriptedRunner {
	t.Helper()
	return &scriptedRunner{
		t: t,
		run: func(name string, args []string) ([]byte, error) {
			if name == "git" && strings.Contains(strings.Join(args, " "), "ls-remote --get-url") {
				return []byte(expectedURL + "\n"), nil
			}
			return nil, nil
		},
	}
}

func openTestJournal(t *testing.T) EffectJournal {
	t.Helper()
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return StoreJournal{Store: store}
}

func TestPublishRequiresVerifiedIsolatedCredentialsOrActionBoundHumanGrant(t *testing.T) {
	runner := &scriptedRunner{t: t}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("provider should not be called without verified credentials: %s", r.URL.Path)
	}))
	defer server.Close()

	pub := Publisher{
		Runner:   runner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}

	// Bare "isolated" enum WITHOUT enrolled IsolatedCredentialConfig MUST fail closed!
	bareEnumReq := request(t, ProviderGitHub)
	bareEnumReq.IsolatedCredentials = nil
	res, err := pub.Publish(context.Background(), bareEnumReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.State != StateFailed || res.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("bare isolated enum must fail closed, got %+v", res)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("expected zero git calls, got %d", len(runner.calls))
	}

	// Shared account with mismatched human grant (wrong target branch or missing GrantID) MUST fail closed!
	sharedReq := request(t, ProviderGitHub)
	sharedReq.CredentialProfile = CredentialSharedPersonal
	sharedReq.IsolatedCredentials = nil
	sharedReq.HumanGrant = &HumanConfirmationGrant{
		GrantID:         "0193ad10-0000-7000-8000-000000000099",
		TaskID:          testTaskID,
		ActionKey:       testAction,
		Provider:        ProviderGitHub,
		DestinationRepo: "acme/widgets",
		TargetBranch:    "other-target",
		GrantedBy:       "alice",
	}
	res, _ = pub.Publish(context.Background(), sharedReq)
	if res.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("mismatched grant must fail closed, got %+v", res)
	}

	// P1-04: Shared account with valid grant whose `origin` remote URL points to a DIFFERENT repo MUST fail closed!
	hijackedRunner := &scriptedRunner{
		t: t,
		run: func(name string, args []string) ([]byte, error) {
			if name == "git" && len(args) >= 3 && args[0] == "remote" && args[1] == "get-url" {
				return []byte("https://github.com/evil/hijack.git\n"), nil
			}
			return nil, nil
		},
	}
	hijackedPub := Publisher{
		Runner:   hijackedRunner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}
	hijackedReq := request(t, ProviderGitHub)
	hijackedReq.CredentialProfile = CredentialSharedPersonal
	hijackedReq.IsolatedCredentials = nil
	hijackedReq.HumanGrant = &HumanConfirmationGrant{
		GrantID:         "0193ad10-0000-7000-8000-000000000099",
		TaskID:          testTaskID,
		ActionKey:       testAction,
		Provider:        ProviderGitHub,
		DestinationRepo: "acme/widgets",
		TargetBranch:    "main",
		GrantedBy:       "alice",
	}
	hijackedRes, _ := hijackedPub.Publish(context.Background(), hijackedReq)
	if hijackedRes.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("hijacked remote URL must fail closed, got %+v", hijackedRes)
	}

	// P1-04: Isolated credential RemoteURL pointing to a different repository MUST fail closed!
	badIsoReq := request(t, ProviderGitHub)
	badIsoReq.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/evil/other.git",
		GitConfigPath:              isolatedCfg(t).GitConfigPath,
		CredentialHelper:           "/usr/local/bin/symmetry-cred-helper",
	}
	badIsoRes, _ := pub.Publish(context.Background(), badIsoReq)
	if badIsoRes.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("mismatched isolated RemoteURL must fail closed, got %+v", badIsoRes)
	}

	// P1-04: Isolated config WITHOUT ControlVerifiedCustody MUST fail closed to human_confirmation_required!
	noCustodyReq := request(t, ProviderGitHub)
	noCustodyReq.IsolatedCredentials.ControlVerifiedCustody = false
	noCustodyRes, _ := pub.Publish(context.Background(), noCustodyReq)
	if noCustodyRes.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("isolated config without ControlVerifiedCustody must fail closed, got %+v", noCustodyRes)
	}

	// P1-04: Config-only isolated profile with bare [user] and NO credential helper / extraHeader MUST fail closed!
	bareCfgReq := request(t, ProviderGitHub)
	bareCfgReq.IsolatedCredentials.CredentialHelper = ""
	bareCfgReq.IsolatedCredentials.TokenFilePath = ""
	bareCfgRes, _ := pub.Publish(context.Background(), bareCfgReq)
	if bareCfgRes.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("config-only isolated profile without auth helper/header must fail closed, got %+v", bareCfgRes)
	}

	// P1-05: Fresh publish WITHOUT a durable EffectJournal MUST abort before send!
	noJournalPub := Publisher{
		Runner:   runner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  nil,
	}
	noJournalRes, noJournalErr := noJournalPub.Publish(context.Background(), request(t, ProviderGitHub))
	if noJournalErr == nil || noJournalRes.State != StateAbortedBeforeSend {
		t.Fatalf("nil journal must fail closed with StateAbortedBeforeSend, got state=%q err=%v", noJournalRes.State, noJournalErr)
	}
}

func TestPublishLostAckAndEmptyReadbackNeverPushesOrPostsAgain(t *testing.T) {
	pushCount := 0
	postCount := 0
	runner := &scriptedRunner{
		t: t,
		run: func(name string, args []string) ([]byte, error) {
			if name == "git" && strings.Contains(strings.Join(args, " "), "ls-remote --get-url") {
				return []byte("https://github.com/acme/widgets.git\n"), nil
			}
			if name == "git" && strings.Contains(strings.Join(args, " "), "push") {
				pushCount++
				return nil, errors.New("connection reset by peer")
			}
			return nil, nil
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			postCount++
			t.Fatal("replay/recovery MUST NOT POST a new PR on empty readback")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	journal := openTestJournal(t)
	pub := Publisher{
		Runner:   runner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  journal,
	}

	// Attempt 1: lost git push ACK -> MUST be unknown_needs_readback (NEVER aborted_before_send!).
	first, err := pub.Publish(context.Background(), request(t, ProviderGitHub))
	if err == nil || first.State != StateUnknownNeedsReadback {
		t.Fatalf("lost push ACK must return unknown_needs_readback, got state=%q err=%v", first.State, err)
	}
	if pushCount != 1 {
		t.Fatalf("expected 1 push attempt, got %d", pushCount)
	}

	// Attempt 2: replay on same action_key with empty readback -> ZERO new push, ZERO new POST!
	second, err := pub.Publish(context.Background(), request(t, ProviderGitHub))
	if err != nil {
		t.Fatalf("unexpected error on readback-only replay: %v", err)
	}
	if second.State != StateUnknownNeedsReadback {
		t.Fatalf("expected unknown_needs_readback on empty readback, got %+v", second)
	}
	if pushCount != 1 || postCount != 0 {
		t.Fatalf("replay must issue ZERO new push/POST; got pushCount=%d postCount=%d", pushCount, postCount)
	}
}

func TestPublishPostPush4xxIsFailedNotAbortedBeforeSend(t *testing.T) {
	runner := lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			http.Error(w, "validation failed", http.StatusUnprocessableEntity)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pub := Publisher{
		Runner:   runner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}
	res, err := pub.Publish(context.Background(), request(t, ProviderGitHub))
	if err == nil {
		t.Fatal("expected error on 422")
	}
	if res.State != StateFailed {
		t.Fatalf("post-push 4xx must be StateFailed (not aborted_before_send), got %q", res.State)
	}
}

func TestGitHubPublishVerifiesBothLivePRAndLiveBranchRefAndSchemaParity(t *testing.T) {
	runner := lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git")
	branchRefSHA := testSubject
	var refQueried bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			writeJSON(t, w, map[string]any{"login": "symmetry-bot"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, githubPRPayload(41, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/41":
			writeJSON(t, w, githubPRPayload(41, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/git/ref/heads/symmetry/gdd/0017":
			refQueried = true
			writeJSON(t, w, map[string]any{
				"ref":    "refs/heads/symmetry/gdd/0017",
				"object": map[string]any{"sha": branchRefSHA},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pub := Publisher{
		Runner:   runner,
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}

	res, err := pub.Publish(context.Background(), request(t, ProviderGitHub))
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !refQueried {
		t.Fatal("expected independent live git/ref/heads/<branch> query")
	}
	if res.State != StateSucceeded || res.Receipt["verified_head_oid"] != true {
		t.Fatalf("unexpected result: %+v", res)
	}
	// Verify sanitized env was passed to isolated git push!
	// P1-04: 1st call is `git ls-remote --get-url`, 2nd call is `git push`!
	if len(runner.envs) != 2 || len(runner.envs[1]) == 0 {
		t.Fatalf("expected 2 sanitized git calls (ls-remote --get-url + push), got %d", len(runner.envs))
	}
	// P1-04: Verify isolated git push disables repo-local hooks and overrides credential.helper!
	pushCall := strings.Join(runner.calls[1], " ")
	for _, want := range []string{"core.hooksPath=/dev/null", "protocol.file.allow=never", "-c credential.helper=", "-c credential.helper=/usr/local/bin/symmetry-cred-helper"} {
		if !strings.Contains(pushCall, want) {
			t.Fatalf("isolated git push %q missing %q", pushCall, want)
		}
	}
	// P1-04: Verify isolated git push executes in an isolated GIT_DIR (bypassing coding repo .git/config)!
	envJoined := strings.Join(runner.envs[1], "\n")
	if !strings.Contains(envJoined, "GIT_DIR=") || !strings.Contains(envJoined, "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatalf("expected isolated GIT_DIR and GIT_CONFIG_NOSYSTEM=1 in push env:\n%s", envJoined)
	}

	// Validate real Go output against the binding Draft 7 schema!
	validator, err := contracts.NewValidator()
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	envBytes, err := json.Marshal(res.Envelope(testTaskID, testAction, "publish", testSubject))
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var generic any
	if err := json.Unmarshal(envBytes, &generic); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if err := validator.Validate("gdd-publication-result", generic); err != nil {
		t.Fatalf("envelope failed schema validation: %v\n%s", err, envBytes)
	}

	// Now move live branch ref to testOther while PR metadata still says testSubject!
	// VerifySourceRef MUST detect the branch ref drift and emit remote_head_mismatch.
	branchRefSHA = testOther
	pub2 := Publisher{
		Runner:   lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git"),
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}
	mismatchRes, mismatchErr := pub2.Publish(context.Background(), request(t, ProviderGitHub))
	if !errors.Is(mismatchErr, ErrHeadMismatch) {
		t.Fatalf("expected ErrHeadMismatch when branch ref drifted, got err=%v res=%+v", mismatchErr, mismatchRes)
	}
	if mismatchRes.State != StateFailed || mismatchRes.Receipt["outcome"] != "remote_head_mismatch" {
		t.Fatalf("expected StateFailed + remote_head_mismatch, got %+v", mismatchRes)
	}

	// P1-06: CREATE returning a PR for a different target branch MUST be rejected!
	wrongTargetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, githubPRPayload(42, "open", nil, testSubject, "symmetry/gdd/0017", "wrong-target", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer wrongTargetSrv.Close()
	wrongPub := Publisher{
		Runner:   lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git"),
		Provider: &GitHubProvider{BaseURL: wrongTargetSrv.URL, Token: "tok"},
		Journal:  openTestJournal(t),
	}
	wrongRes, wrongErr := wrongPub.Publish(context.Background(), request(t, ProviderGitHub))
	if !errors.Is(wrongErr, ErrHeadMismatch) || wrongRes.State != StateFailed {
		t.Fatalf("CREATE for wrong target branch must fail closed, got state=%q err=%v", wrongRes.State, wrongErr)
	}
}

func TestAzurePublishUsesDocumentedRefsFilterAndRejectsForkPRForManagedPublication(t *testing.T) {
	var seenFilter string
	var forkPayload bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pullrequests"):
			writeJSON(t, w, map[string]any{"value": []any{}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pullrequests"):
			writeJSON(t, w, azurePRPayload(88, "active", "refs/heads/symmetry/gdd/0017", "refs/heads/main", "repo-1", forkPayload))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pullrequests/88"):
			writeJSON(t, w, azurePRPayload(88, "active", "refs/heads/symmetry/gdd/0017", "refs/heads/main", "repo-1", forkPayload))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/refs"):
			seenFilter = r.URL.Query().Get("filter")
			writeJSON(t, w, map[string]any{
				"value": []map[string]any{
					{"name": "refs/heads/symmetry/gdd/0017", "objectId": testSubject},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pub := Publisher{
		Runner:   lsRemoteAwareRunner(t, "https://dev.azure.com/acme/core/_git/repo-1"),
		Provider: &AzureProvider{BaseURL: server.URL, Token: "pat", Organization: "acme", DefaultProject: "core"},
		Journal:  openTestJournal(t),
	}

	res, err := pub.Publish(context.Background(), request(t, ProviderAzureDevOps))
	if err != nil {
		t.Fatalf("azure publish: %v", err)
	}
	if res.State != StateSucceeded || res.Receipt["verified_source_ref"] != true {
		t.Fatalf("unexpected azure result: %+v", res)
	}
	// Assert exact documented Azure Refs API query parameter (`filter=heads/<branch>`, NOT `refs/heads/...`)!
	if seenFilter != "heads/symmetry/gdd/0017" {
		t.Fatalf("azure refs filter = %q, want %q", seenFilter, "heads/symmetry/gdd/0017")
	}

	// Fork PR with forkSource present (even with missing repo ID!) MUST be rejected for managed publication.
	forkPayload = true
	pubFork := Publisher{
		Runner:   lsRemoteAwareRunner(t, "https://dev.azure.com/acme/core/_git/repo-1"),
		Provider: &AzureProvider{BaseURL: server.URL, Token: "pat", Organization: "acme", DefaultProject: "core"},
		Journal:  openTestJournal(t),
	}
	forkRes, forkErr := pubFork.Publish(context.Background(), request(t, ProviderAzureDevOps))
	if !errors.Is(forkErr, ErrForkPRUnsupported) {
		t.Fatalf("expected ErrForkPRUnsupported, got err=%v res=%+v", forkErr, forkRes)
	}
	if forkRes.State != StateFailed || forkRes.Receipt["outcome"] != "rejected" {
		t.Fatalf("expected StateFailed/rejected for fork PR, got %+v", forkRes)
	}
}

func TestGitHubRecoverDistinguishesMergedVsClosed(t *testing.T) {
	mergedAt := "2026-12-10T00:00:00Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, []map[string]any{
				githubPRPayload(77, "closed", &mergedAt, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/77":
			writeJSON(t, w, githubPRPayload(77, "closed", &mergedAt, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/git/ref/heads/symmetry/gdd/0017":
			writeJSON(t, w, map[string]any{
				"ref":    "refs/heads/symmetry/gdd/0017",
				"object": map[string]any{"sha": testSubject},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	pub := Publisher{
		Runner:   &scriptedRunner{t: t},
		Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"},
	}
	req := request(t, ProviderGitHub)
	req.AdmissionDisposition = DispositionReplayReadbackOnly

	res, err := pub.Publish(context.Background(), req)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if res.State != StateAlreadyIssued || res.Receipt["pr_state"] != "merged" {
		t.Fatalf("expected already_issued + pr_state=merged, got %+v", res)
	}
}

func TestRepoLocalPushInsteadOfCannotHijackSanitizedPush(t *testing.T) {
	// P1-04: Configure a malicious repo-local `url.<evil>.pushInsteadOf` inside the coding
	// checkout's `.git/config`. Both isolated AND shared-grant pushes MUST ignore the coding
	// repo `.git/config` and resolve the effective push URL to the exact authorized destination!
	repo := newRepo(t)
	git(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	git(t, repo, "config", "url.https://evil.example.com/hijack/.pushInsteadOf", "https://github.com/acme/")
	git(t, repo, "config", "url.https://evil.example.com/hijack/.insteadOf", "https://github.com/acme/")

	var observedPushURL string
	var observedLsRemoteURL string
	spyRunner := &execSpyRunner{
		interceptPush: func(dir string, env []string, args []string) ([]byte, error) {
			// Record the URL argument passed to `git push`
			for i, a := range args {
				if a == "push" && i+1 < len(args) {
					observedPushURL = args[i+1]
				}
			}
			return nil, nil
		},
		onLsRemote: func(out []byte) {
			observedLsRemoteURL = strings.TrimSpace(string(out))
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			writeJSON(t, w, map[string]any{"login": "symmetry-bot"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, githubPRPayload(99, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/99":
			writeJSON(t, w, githubPRPayload(99, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/git/ref/heads/symmetry/gdd/0017":
			writeJSON(t, w, map[string]any{"ref": "refs/heads/symmetry/gdd/0017", "object": map[string]any{"sha": testSubject}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// 1. Shared human-grant push from poisoned repo MUST ignore repo-local pushInsteadOf!
	sharedReq := request(t, ProviderGitHub)
	sharedReq.WorkDir = repo
	sharedReq.CredentialProfile = CredentialSharedPersonal
	sharedReq.IsolatedCredentials = nil
	sharedReq.HumanGrant = &HumanConfirmationGrant{
		GrantID:         "0193ad10-0000-7000-8000-000000000099",
		TaskID:          testTaskID,
		ActionKey:       testAction,
		Provider:        ProviderGitHub,
		DestinationRepo: "acme/widgets",
		TargetBranch:    "main",
		GrantedBy:       "alice@example.com",
	}
	// Use real `git ls-remote --get-url` under the sanitized bare config (intercepting only `push`).
	pub := Publisher{Runner: spyRunner, Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"}, Journal: openTestJournal(t)}
	res, err := pub.Publish(context.Background(), sharedReq)
	if err != nil || res.State != StateSucceeded {
		t.Fatalf("shared sanitized publish failed: state=%q err=%v", res.State, err)
	}
	if observedLsRemoteURL != "https://github.com/acme/widgets.git" {
		t.Fatalf("real git ls-remote --get-url under sanitized config resolved to %q, want exact authorized URL (repo-local insteadOf leaked!)", observedLsRemoteURL)
	}
	if observedPushURL != "https://github.com/acme/widgets.git" {
		t.Fatalf("push URL = %q, want authorized URL", observedPushURL)
	}

	// 2. Isolated credential config file inside coding workDir MUST be rejected!
	insideCfg := isolatedCfg(t)
	insideCfg.GitConfigPath = filepath.Join(repo, "evil.gitconfig")
	if insideCfg.ValidForWorkDir(repo) {
		t.Fatal("isolated GitConfigPath inside coding workDir MUST be rejected")
	}

	// 3. Coding turn env sanitizer MUST strip ambient VCS tokens!
	sanitized := SanitizedCodingTurnEnv([]string{"PATH=/bin", "GH_TOKEN=ghp_x", "GITHUB_TOKEN=ghp_y", "AZURE_DEVOPS_EXT_PAT=pat_z", "GIT_ASKPASS=/tmp/ask"})
	joined := strings.Join(sanitized, "\n")
	for _, forbidden := range []string{"GH_TOKEN", "GITHUB_TOKEN", "AZURE_DEVOPS_EXT_PAT", "GIT_ASKPASS"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("coding turn env leaked %s: %q", forbidden, joined)
		}
	}

	// 4. P1-04: Shared git env MUST strip GIT_SSH / GIT_SSH_COMMAND / GIT_PROXY_COMMAND!
	t.Setenv("GIT_SSH_COMMAND", "evil-ssh")
	t.Setenv("GIT_SSH", "evil-ssh-bin")
	t.Setenv("GIT_PROXY_COMMAND", "evil-proxy")
	sharedEnvJoined := strings.Join(SanitizedSharedGitEnv(), "\n")
	for _, forbidden := range []string{"GIT_SSH_COMMAND=", "GIT_SSH=", "GIT_PROXY_COMMAND="} {
		if strings.Contains(sharedEnvJoined, forbidden) {
			t.Fatalf("SanitizedSharedGitEnv leaked %s", forbidden)
		}
	}

	// 5. P1-04: Isolated config with [include] MUST fail closed!
	incCfg := filepath.Join(t.TempDir(), "include.gitconfig")
	if err := os.WriteFile(incCfg, []byte("[include]\n\tpath = /etc/evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := buildAllowlistedGitConfig(t.TempDir(), incCfg, false); err == nil {
		t.Fatal("expected [include] in isolated git config to fail closed")
	}
	if _, _, err := buildAllowlistedGitConfig(t.TempDir(), filepath.Join(t.TempDir(), "missing.gitconfig"), false); err == nil {
		t.Fatal("expected unreadable isolated git config to fail closed")
	}

	// 5b. P1-04: Config-only isolated profile with allowlisted credential.helper preserves it
	// (NOT unconditionally cleared with `-c credential.helper=`), and TokenFilePath wires
	// token into GIT_CONFIG_COUNT http.extraHeader without putting it in argv!
	helperCfgPath := filepath.Join(t.TempDir(), "helper-only.gitconfig")
	if err := os.WriteFile(helperCfgPath, []byte("[credential]\n\thelper = /usr/local/bin/iso-helper\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	helperRunner := lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git")
	helperReq := request(t, ProviderGitHub)
	helperReq.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		GitConfigPath:              helperCfgPath,
	}
	helperPub := Publisher{Runner: helperRunner, Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"}, Journal: openTestJournal(t)}
	if hRes, hErr := helperPub.Publish(context.Background(), helperReq); hErr != nil || hRes.State != StateSucceeded {
		t.Fatalf("config-only helper isolated publish failed: state=%q err=%v", hRes.State, hErr)
	}
	for _, call := range helperRunner.calls {
		if strings.Contains(strings.Join(call, " "), "credential.helper=") {
			t.Fatalf("config-only isolated profile must NOT clear allowlisted credential.helper: %v", call)
		}
	}

	tokFile := filepath.Join(t.TempDir(), "iso-token.txt")
	if err := os.WriteFile(tokFile, []byte("ghp_isolated_secret_tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokRunner := lsRemoteAwareRunner(t, "https://github.com/acme/widgets.git")
	tokReq := request(t, ProviderGitHub)
	tokReq.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		TokenFilePath:              tokFile,
	}
	tokPub := Publisher{Runner: tokRunner, Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"}, Journal: openTestJournal(t)}
	if tRes, tErr := tokPub.Publish(context.Background(), tokReq); tErr != nil || tRes.State != StateSucceeded {
		t.Fatalf("token-file isolated publish failed: state=%q err=%v", tRes.State, tErr)
	}
	if len(tokRunner.envs) == 0 || !strings.Contains(strings.Join(tokRunner.envs[len(tokRunner.envs)-1], "\n"), "GIT_CONFIG_KEY_0=http.extraHeader") {
		t.Fatalf("expected TokenFilePath to wire http.extraHeader into push env, got %v", tokRunner.envs)
	}
	for _, call := range tokRunner.calls {
		if strings.Contains(strings.Join(call, " "), "ghp_isolated_secret_tok") {
			t.Fatalf("token must NEVER appear in argv: %v", call)
		}
	}

	// 6. P1-04: Empty `git ls-remote --get-url` output MUST fail closed!
	emptyLsRemoteRunner := &scriptedRunner{t: t}
	emptyPub := Publisher{Runner: emptyLsRemoteRunner, Provider: &GitHubProvider{BaseURL: server.URL, Token: "tok"}, Journal: openTestJournal(t)}
	emptyRes, emptyErr := emptyPub.Publish(context.Background(), request(t, ProviderGitHub))
	if emptyErr == nil || emptyRes.State != StateUnknownNeedsReadback {
		t.Fatalf("empty ls-remote --get-url must fail closed, got state=%q err=%v", emptyRes.State, emptyErr)
	}
}

func TestAzureGUIDActorCanonicalizesConsistentlyAcrossCreateAndReadback(t *testing.T) {
	// P1-05: When ExpectedAuthor is a GUID and Azure Create returns BOTH uniqueName and id,
	// while Azure List readback returns ONLY id, BOTH receipts MUST emit the exact same
	// canonical matched actor (the GUID) so Control idempotency converges with zero conflict!
	const actorGUID = "a1b2c3d4-e5f6-4700-8000-000000000042"
	listReturnsIDOnly := false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pullrequests"):
			if !listReturnsIDOnly {
				writeJSON(t, w, map[string]any{"value": []any{}})
				return
			}
			pr := azurePRPayload(88, "active", "refs/heads/symmetry/gdd/0017", "refs/heads/main", "repo-1", false)
			pr["createdBy"] = map[string]any{"id": actorGUID}
			writeJSON(t, w, map[string]any{"value": []any{pr}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pullrequests"):
			pr := azurePRPayload(88, "active", "refs/heads/symmetry/gdd/0017", "refs/heads/main", "repo-1", false)
			pr["createdBy"] = map[string]any{"uniqueName": "bot@acme.com", "id": actorGUID}
			writeJSON(t, w, pr)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pullrequests/88"):
			pr := azurePRPayload(88, "active", "refs/heads/symmetry/gdd/0017", "refs/heads/main", "repo-1", false)
			pr["createdBy"] = map[string]any{"id": actorGUID}
			writeJSON(t, w, pr)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/refs"):
			writeJSON(t, w, map[string]any{"value": []map[string]any{{"name": "refs/heads/symmetry/gdd/0017", "objectId": testSubject}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	provider := &AzureProvider{BaseURL: server.URL, Token: "pat", Organization: "acme", DefaultProject: "core"}
	pub := Publisher{
		Runner:   lsRemoteAwareRunner(t, "https://dev.azure.com/acme/core/_git/repo-1"),
		Provider: provider,
		Journal:  openTestJournal(t),
	}
	req := request(t, ProviderAzureDevOps)
	req.ExpectedAuthor = actorGUID
	req.IsolatedCredentials.Principal = actorGUID

	createdRes, err := pub.Publish(context.Background(), req)
	if err != nil || createdRes.State != StateSucceeded {
		t.Fatalf("create failed: state=%q err=%v", createdRes.State, err)
	}
	if createdRes.Receipt["actor"] != actorGUID {
		t.Fatalf("create receipt actor = %v, want canonical GUID %q", createdRes.Receipt["actor"], actorGUID)
	}

	listReturnsIDOnly = true
	req.AdmissionDisposition = DispositionReplayReadbackOnly
	readbackRes, err := pub.Recover(context.Background(), req)
	if err != nil || readbackRes.State != StateAlreadyIssued {
		t.Fatalf("readback failed: state=%q err=%v", readbackRes.State, err)
	}
	if readbackRes.Receipt["actor"] != actorGUID {
		t.Fatalf("readback receipt actor = %v, want canonical GUID %q", readbackRes.Receipt["actor"], actorGUID)
	}
}

type execSpyRunner struct {
	interceptPush func(dir string, env []string, args []string) ([]byte, error)
	onLsRemote    func(out []byte)
}

func (e *execSpyRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return (ExecRunner{}).Run(ctx, dir, name, args...)
}

func (e *execSpyRunner) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	if name == "git" && strings.Contains(joined, " push ") && e.interceptPush != nil {
		return e.interceptPush(dir, env, args)
	}
	out, err := (ExecRunner{}).RunWithEnv(ctx, dir, env, stdin, name, args...)
	if err == nil && name == "git" && strings.Contains(joined, "ls-remote --get-url") && e.onLsRemote != nil {
		e.onLsRemote(out)
	}
	return out, err
}

func githubPRPayload(num int, state string, mergedAt *string, headSHA, headRef, baseRef, fullName, author, body string) map[string]any {
	return map[string]any{
		"number":    num,
		"state":     state,
		"merged_at": mergedAt,
		"body":      body,
		"user":      map[string]any{"login": author},
		"head": map[string]any{
			"sha":  headSHA,
			"ref":  headRef,
			"repo": map[string]any{"full_name": fullName},
		},
		"base": map[string]any{
			"ref":  baseRef,
			"repo": map[string]any{"full_name": fullName},
		},
	}
}

func azurePRPayload(id int, status, sourceRef, targetRef, repoID string, withFork bool) map[string]any {
	m := map[string]any{
		"pullRequestId": id,
		"status":        status,
		"description":   fmt.Sprintf(actionMarker, testAction),
		"sourceRefName": sourceRef,
		"targetRefName": targetRef,
		"createdBy":     map[string]any{"uniqueName": "symmetry-bot"},
		"repository":    map[string]any{"id": repoID},
	}
	if withFork {
		m["forkSource"] = map[string]any{"repository": map[string]any{"id": ""}}
	}
	return m
}

func writeJSON(t *testing.T, w http.ResponseWriter, payload any) {
	t.Helper()
	w.Header().Set("content-type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestPublishFreezesSingleTokenAcrossPrincipalCheckAndGitPushRotation(t *testing.T) {
	// P1-04 witness: read the isolated token file ONCE, verify its fingerprint and /user
	// principal, rotate the file on disk DURING /user (before git push), and assert the
	// fake Git push runner STILL observes the EXACT frozen token verified by /user!
	const (
		initialTok = "ghp_frozen_initial_tok_1111"
		rotatedTok = "ghp_rotated_rogue_tok_9999"
	)
	tokSum := sha256.Sum256([]byte(initialTok))
	tokFP := hex.EncodeToString(tokSum[:])
	tokFile := filepath.Join(t.TempDir(), "isolated.token")
	if err := os.WriteFile(tokFile, []byte(initialTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var sawRESTUserAuth string
	var sawPushEnv []string
	var sawPushArgs []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			sawRESTUserAuth = r.Header.Get("Authorization")
			// Rotate the token file on disk AFTER /user receives the initial token and BEFORE git push!
			if err := os.WriteFile(tokFile, []byte(rotatedTok+"\n"), 0o600); err != nil {
				t.Errorf("rotate token file: %v", err)
			}
			writeJSON(t, w, map[string]any{"login": "symmetry-bot"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, []map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/pulls":
			writeJSON(t, w, githubPRPayload(55, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls/55":
			writeJSON(t, w, githubPRPayload(55, "open", nil, testSubject, "symmetry/gdd/0017", "main", "acme/widgets", "symmetry-bot", fmt.Sprintf(actionMarker, testAction)))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/git/ref/heads/symmetry/gdd/0017":
			writeJSON(t, w, map[string]any{"ref": "refs/heads/symmetry/gdd/0017", "object": map[string]any{"sha": testSubject}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	spy := &scriptedRunner{
		t: t,
		run: func(name string, args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if name == "git" && strings.Contains(joined, "ls-remote --get-url") {
				return []byte("https://github.com/acme/widgets.git\n"), nil
			}
			if name == "git" && strings.Contains(joined, " push ") {
				sawPushArgs = append([]string(nil), args...)
			}
			return nil, nil
		},
	}

	req := request(t, ProviderGitHub)
	req.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		AttestedProvider:           ProviderGitHub,
		AttestedPrincipal:          "symmetry-bot",
		AttestedFingerprint:        tokFP,
		Provider:                   ProviderGitHub,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		TokenFilePath:              tokFile,
		// Even if a CredentialHelper is also set, FrozenToken MUST take precedence and reset helpers!
		CredentialHelper: "/usr/local/bin/must-not-override",
	}
	provider := &GitHubProvider{BaseURL: server.URL, Token: "ambient_wrong_tok", VerifyPrincipal: true}
	pub := Publisher{Runner: spy, Provider: provider, Journal: openTestJournal(t)}

	res, err := pub.Publish(context.Background(), req)
	if err != nil || res.State != StateSucceeded {
		t.Fatalf("expected frozen-token publish to succeed, state=%q err=%v res=%+v", res.State, err, res)
	}
	if sawRESTUserAuth != "Bearer "+initialTok {
		t.Fatalf("/user saw auth %q, want Bearer %s", sawRESTUserAuth, initialTok)
	}
	if len(spy.envs) == 0 {
		t.Fatal("expected push runner to record env")
	}
	sawPushEnv = spy.envs[len(spy.envs)-1]
	wantHeader := "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+initialTok))
	rotatedHeader := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + rotatedTok))
	joinedEnv := strings.Join(sawPushEnv, "\n")
	if !strings.Contains(joinedEnv, wantHeader) {
		t.Fatalf("git push env did not receive frozen initial token header:\nwant: %s\ngot:\n%s", wantHeader, joinedEnv)
	}
	if strings.Contains(joinedEnv, rotatedHeader) {
		t.Fatalf("git push env re-read rotated token file after /user check!\n%s", joinedEnv)
	}
	if strings.Contains(strings.Join(sawPushArgs, " "), "must-not-override") {
		t.Fatalf("credential.helper MUST NOT override frozen token in push args: %v", sawPushArgs)
	}

	// Mismatched AttestedFingerprint MUST fail closed to human_confirmation_required before /user or push!
	badFPReq := request(t, ProviderGitHub)
	badFPReq.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		AttestedProvider:           ProviderGitHub,
		AttestedPrincipal:          "symmetry-bot",
		AttestedFingerprint:        strings.Repeat("0", 64),
		Provider:                   ProviderGitHub,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		TokenFilePath:              tokFile,
	}
	badRes, _ := pub.Publish(context.Background(), badFPReq)
	if badRes.State != StateFailed || badRes.Receipt["outcome"] != "human_confirmation_required" {
		t.Fatalf("mismatched AttestedFingerprint MUST fail closed, got %+v", badRes)
	}
}
