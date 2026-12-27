package gdd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

const testReviewAction = "prreview:submit:0f4c2a91"

func TestPosterSubmitsGitHubCommitBoundReviewViaStdinJSONAndValidatesSchema(t *testing.T) {
	runner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
			return []byte("symmetry-bot\n"), nil
		}
		return []byte(`{"id": 91, "commit_id": "` + testSubject + `", "user": {"login": "symmetry-bot"}}`), nil
	}}

	env, err := Poster{Runner: runner, Journal: openTestJournal(t), GitHubHost: "github.com", GitHubToken: "ghp_pinned_poster_tok"}.Submit(context.Background(), PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "One medium finding.",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if env["state"] != StateSucceeded {
		t.Fatalf("state = %v", env["state"])
	}
	remote := env["remote_receipt"].(map[string]any)
	if remote["review_id"] != 91 || remote["commit_oid"] != testSubject || remote["outcome"] != "posted" {
		t.Fatalf("remote_receipt = %+v", remote)
	}

	// Verify GitHub uses `--input -` stdin JSON (never body in argv!) and embeds action marker.
	// P1-07: BOTH calls pin `--hostname github.com` AND `GH_TOKEN=ghp_pinned_poster_tok`!
	if len(runner.calls) != 2 || len(runner.envs) != 2 {
		t.Fatalf("expected 2 gh calls (principal check + POST) with pinned envs, got calls=%d envs=%d", len(runner.calls), len(runner.envs))
	}
	for idx := range 2 {
		if !strings.Contains(strings.Join(runner.calls[idx], " "), "--hostname github.com") {
			t.Fatalf("gh call %d missing pinned --hostname: %v", idx, runner.calls[idx])
		}
		if !strings.Contains(strings.Join(runner.envs[idx], "\n"), "GH_TOKEN=ghp_pinned_poster_tok") {
			t.Fatalf("gh call %d missing pinned GH_TOKEN", idx)
		}
	}
	call := strings.Join(runner.calls[1], " ")
	for _, want := range []string{"gh api --hostname github.com", "repos/acme/widgets/pulls/12/reviews", "--method POST", "--input -"} {
		if !strings.Contains(call, want) {
			t.Fatalf("gh call %q missing %q", call, want)
		}
	}
	if strings.Contains(call, "One medium finding") {
		t.Fatalf("review body must NEVER be passed in argv: %q", call)
	}
	var payload map[string]any
	if err := json.Unmarshal(runner.stdins[1], &payload); err != nil {
		t.Fatalf("unmarshal stdin payload: %v", err)
	}
	if payload["commit_id"] != testSubject || payload["event"] != "COMMENT" {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.Contains(payload["body"].(string), fmt.Sprintf(actionMarker, testReviewAction)) {
		t.Fatalf("payload body missing action marker: %q", payload["body"])
	}

	// Validate real Go output against the protocol schema.
	validatePublicationEnvelope(t, env)

	// P1-08: Absent remote commit_id MUST NOT be accepted or substituted with sub.CommitOID!
	missingCommitRunner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
			return []byte("symmetry-bot\n"), nil
		}
		return []byte(`{"id": 92, "user": {"login": "symmetry-bot"}}`), nil
	}}
	missingEnv, missingErr := Poster{Runner: missingCommitRunner, Journal: openTestJournal(t), GitHubToken: "ghp_pinned_poster_tok"}.Submit(context.Background(), PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "One medium finding.",
	})
	if missingErr == nil || missingEnv["state"] != StateUnknownNeedsReadback {
		t.Fatalf("absent remote commit_id must fail closed, got state=%v err=%v", missingEnv["state"], missingErr)
	}

	// P1-07: Absent remote user.login on fresh GitHub ACK MUST fail closed!
	missingActorRunner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
			return []byte("symmetry-bot\n"), nil
		}
		return []byte(`{"id": 93, "commit_id": "` + testSubject + `"}`), nil
	}}
	missingActorEnv, missingActorErr := Poster{Runner: missingActorRunner, Journal: openTestJournal(t), GitHubToken: "ghp_pinned_poster_tok"}.Submit(context.Background(), PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "One medium finding.",
	})
	if missingActorErr == nil || missingActorEnv["state"] != StateUnknownNeedsReadback {
		t.Fatalf("absent remote actor on GitHub fresh ACK must fail closed, got state=%v err=%v", missingActorEnv["state"], missingActorErr)
	}

	// P1-07: Mismatched active GitHub CLI principal MUST abort BEFORE issuing ANY POST!
	postAttempted := false
	wrongCLIPrincipal := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
			return []byte("personal-alice\n"), nil
		}
		postAttempted = true
		return nil, errors.New("POST must never run on principal mismatch")
	}}
	abortEnv, abortErr := Poster{Runner: wrongCLIPrincipal, Journal: openTestJournal(t), GitHubToken: "ghp_pinned_poster_tok"}.Submit(context.Background(), PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "One medium finding.",
	})
	if abortErr == nil || abortEnv["state"] != StateAbortedBeforeSend || postAttempted {
		t.Fatalf("mismatched gh principal must abort before POST; state=%v postAttempted=%v err=%v", abortEnv["state"], postAttempted, abortErr)
	}
}

func TestPosterReplayAndLostResponsePerformsReadbackNeverDoublePosts(t *testing.T) {
	postCalls := 0
	getCalls := 0
	runner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if name == "gh" && strings.Contains(joined, "user --jq .login") {
			return []byte("symmetry-bot\n"), nil
		}
		if strings.Contains(joined, "--method POST") {
			postCalls++
			return nil, errors.New("connection reset after write")
		}
		if strings.Contains(joined, "--method GET") {
			getCalls++
			return []byte(fmt.Sprintf(`[{"id": 505, "commit_id": %q, "body": "%s\n\nOne medium finding.", "user": {"login": "symmetry-bot"}}]`,
				testSubject, fmt.Sprintf(actionMarker, testReviewAction))), nil
		}
		return nil, errors.New("unexpected command")
	}}

	journal := openTestJournal(t)
	poster := Poster{Runner: runner, Journal: journal, GitHubToken: "ghp_pinned_poster_tok"}
	sub := PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "One medium finding.",
	}

	// First attempt loses response -> unknown_needs_readback.
	first, err := poster.Submit(context.Background(), sub)
	if err == nil || first["state"] != StateUnknownNeedsReadback {
		t.Fatalf("expected unknown_needs_readback on lost response, got state=%v err=%v", first["state"], err)
	}
	if postCalls != 1 {
		t.Fatalf("expected 1 POST, got %d", postCalls)
	}

	// Second attempt (journal recorded prior send!) MUST NOT POST again; reads back review 505!
	second, err := poster.Submit(context.Background(), sub)
	if err != nil {
		t.Fatalf("recovery readback failed: %v", err)
	}
	if second["state"] != StateAlreadyIssued {
		t.Fatalf("expected already_issued, got %+v", second)
	}
	if postCalls != 1 || getCalls != 1 {
		t.Fatalf("expected postCalls=1 getCalls=1, got postCalls=%d getCalls=%d", postCalls, getCalls)
	}
	validatePublicationEnvelope(t, second)
}

func TestPosterSubmitsAzureInMemoryThreadsRESTAndVerifiesReturnedIteration(t *testing.T) {
	var seenAuth string
	var seenPath string
	var seenBody map[string]any
	returnNullContext := false

	// P1-12: Loopback TLS server proving HTTPS is enforced for Azure DevOps Threads POST!
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path + "?" + r.URL.RawQuery
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/_apis/connectionData") {
			writeJSON(t, w, map[string]any{
				"authenticatedUser": map[string]any{
					"id":         "ado-bot-guid-1",
					"uniqueName": "symmetry-bot@acme.com",
				},
			})
			return
		}
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&seenBody); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			resp := map[string]any{
				"id": 77,
				"comments": []map[string]any{
					{"content": "ok", "author": map[string]any{"id": "ado-bot-guid-1", "uniqueName": "symmetry-bot@acme.com"}},
				},
			}
			if !returnNullContext {
				resp["pullRequestThreadContext"] = map[string]any{
					"iterationContext": map[string]any{
						"firstComparingIteration":  4,
						"secondComparingIteration": 4,
					},
				}
			}
			writeJSON(t, w, resp)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	runner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name != "az" || len(args) < 2 || args[0] != "account" || args[1] != "get-access-token" {
			t.Fatalf("unexpected az invocation (must NOT call az devops invoke --in-file -): %s %v", name, args)
		}
		return []byte("ado-native-bearer-token\n"), nil
	}}

	poster := Poster{Runner: runner, Journal: openTestJournal(t), AzureBaseURL: server.URL, HTTPClient: server.Client()}
	sub := PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            testReviewAction,
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderAzureDevOps,
		Repository:           "acme/core/repo-1",
		Organization:         "acme",
		Project:              "core",
		RepositoryID:         "repo-1",
		ExpectedActor:        "symmetry-bot@acme.com",
		Number:               19,
		CommitOID:            testSubject,
		IterationID:          4,
		Body:                 "One high finding.",
	}

	env, err := poster.Submit(context.Background(), sub)
	if err != nil {
		t.Fatalf("azure submit: %v", err)
	}
	if seenAuth != "Bearer ado-native-bearer-token" {
		t.Fatalf("auth = %q", seenAuth)
	}
	if seenPath != "/acme/core/_apis/git/repositories/repo-1/pullRequests/19/threads?api-version=7.1" {
		t.Fatalf("path = %q", seenPath)
	}
	remote := env["remote_receipt"].(map[string]any)
	if remote["review_id"] != 77 || remote["iteration_id"] != 4 || remote["verification"] != "iteration_bound" {
		t.Fatalf("remote_receipt = %+v", remote)
	}
	validatePublicationEnvelope(t, env)

	// P1-07: Azure GUID configured as ExpectedActor MUST match on fresh ACK even when
	// `uniqueName` is ALSO present on the returned comment author!
	guidSub := sub
	guidSub.ActionKey = "prreview:submit:guidmatch01"
	guidSub.ExpectedActor = "ado-bot-guid-1"
	guidPoster := Poster{Runner: runner, Journal: openTestJournal(t), AzureBaseURL: server.URL, HTTPClient: server.Client()}
	guidEnv, guidErr := guidPoster.Submit(context.Background(), guidSub)
	if guidErr != nil || guidEnv["state"] != StateSucceeded {
		t.Fatalf("expected Azure GUID actor to match fresh ACK alongside uniqueName; state=%v err=%v", guidEnv["state"], guidErr)
	}
	if guidEnv["remote_receipt"].(map[string]any)["actor"] != "ado-bot-guid-1" {
		t.Fatalf("expected matched GUID actor in receipt, got %+v", guidEnv["remote_receipt"])
	}

	// If server returns null pullRequestThreadContext, poster MUST NOT copy request iteration as verified!
	returnNullContext = true
	poster2 := Poster{Runner: runner, Journal: openTestJournal(t), AzureBaseURL: server.URL, HTTPClient: server.Client()}
	env2, err := poster2.Submit(context.Background(), sub)
	if err == nil || env2["state"] != StateUnknownNeedsReadback {
		t.Fatalf("null returned iteration context must fail verification, got state=%v err=%v", env2["state"], err)
	}

	// P1-12: Plain http:// Azure endpoint MUST be refused BEFORE calling `az account get-access-token`!
	azCalled := false
	httpGuardRunner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		azCalled = true
		return []byte("should-never-be-acquired\n"), nil
	}}
	httpPoster := Poster{Runner: httpGuardRunner, Journal: openTestJournal(t), AzureBaseURL: "http://127.0.0.1:9999"}
	httpEnv, httpErr := httpPoster.Submit(context.Background(), sub)
	if httpErr == nil || httpEnv["state"] != StateAbortedBeforeSend {
		t.Fatalf("plain http:// Azure endpoint must be refused before send, got state=%v err=%v", httpEnv["state"], httpErr)
	}
	if azCalled {
		t.Fatal("az account get-access-token must NEVER be called for plain http:// endpoint")
	}

	// P1-07: Mismatched/missing author on fresh Azure DevOps ACK MUST fail closed!
	badActorSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/_apis/connectionData") {
			writeJSON(t, w, map[string]any{
				"authenticatedUser": map[string]any{"uniqueName": "symmetry-bot@acme.com"},
			})
			return
		}
		writeJSON(t, w, map[string]any{
			"id": 78,
			"comments": []map[string]any{
				// P1-07: displayName-only without uniqueName or id MUST NOT satisfy actor binding!
				{"content": "ok", "author": map[string]any{"displayName": "symmetry-bot@acme.com"}},
			},
			"pullRequestThreadContext": map[string]any{
				"iterationContext": map[string]any{"firstComparingIteration": 4, "secondComparingIteration": 4},
			},
		})
	}))
	defer badActorSrv.Close()
	badActorPoster := Poster{Runner: runner, Journal: openTestJournal(t), AzureBaseURL: badActorSrv.URL, HTTPClient: badActorSrv.Client()}
	badActorEnv, badActorErr := badActorPoster.Submit(context.Background(), sub)
	if badActorErr == nil || badActorEnv["state"] != StateUnknownNeedsReadback {
		t.Fatalf("displayName-only Azure fresh ACK actor must fail closed, got state=%v err=%v", badActorEnv["state"], badActorErr)
	}

	// P1-07: Pre-send Azure principal mismatch MUST abort BEFORE issuing ANY thread POST!
	adoPostCalled := false
	wrongAdoPrincipalSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/_apis/connectionData") {
			writeJSON(t, w, map[string]any{
				// Even if properties.Account.$value matches ExpectedActor, preflight MUST use ONLY
				// `uniqueName`/`id` (exact same rule as fresh ACK and readback)!
				"authenticatedUser": map[string]any{
					"uniqueName": "wrong-human@acme.com",
					"properties": map[string]any{"Account": map[string]any{"$value": "symmetry-bot@acme.com"}},
				},
			})
			return
		}
		adoPostCalled = true
		http.Error(w, "POST must not execute", http.StatusInternalServerError)
	}))
	defer wrongAdoPrincipalSrv.Close()
	wrongAdoPoster := Poster{Runner: runner, Journal: openTestJournal(t), AzureBaseURL: wrongAdoPrincipalSrv.URL, HTTPClient: wrongAdoPrincipalSrv.Client()}
	wrongAdoEnv, wrongAdoErr := wrongAdoPoster.Submit(context.Background(), sub)
	if wrongAdoErr == nil || wrongAdoEnv["state"] != StateAbortedBeforeSend || adoPostCalled {
		t.Fatalf("mismatched Azure principal must abort before POST; state=%v postCalled=%v err=%v", wrongAdoEnv["state"], adoPostCalled, wrongAdoErr)
	}

	// P1-07: GitHub Enterprise Server host MUST pin GH_ENTERPRISE_TOKEN and unset GH_TOKEN!
	t.Setenv("GH_TOKEN", "ambient-should-be-stripped")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ambient-ent-should-be-stripped")
	// P1-07: GitHub Enterprise Cloud data residency (*.ghe.com) and github.localhost MUST pin GH_TOKEN
	// and unset GH_ENTERPRISE_TOKEN per `gh help environment`!
	for _, dotComHost := range []string{"github.com", "acme.ghe.com", "github.localhost"} {
		cloudRunner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
			if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
				return []byte("symmetry-bot\n"), nil
			}
			return []byte(`{"id": 98, "commit_id": "` + testSubject + `", "user": {"login": "symmetry-bot"}}`), nil
		}}
		cloudEnv, cloudErr := Poster{Runner: cloudRunner, Journal: openTestJournal(t), GitHubHost: dotComHost, GitHubToken: "ghp_cloud_tok"}.Submit(context.Background(), PosterSubmission{
			TaskID:               testTaskID,
			ActionKey:            "prreview:submit:cloud001",
			AdmissionDisposition: DispositionFresh,
			Provider:             ProviderGitHub,
			Repository:           "acme/widgets",
			ExpectedActor:        "symmetry-bot",
			Number:               12,
			CommitOID:            testSubject,
			Body:                 "Cloud review.",
		})
		if cloudErr != nil || cloudEnv["state"] != StateSucceeded {
			t.Fatalf("%s submit failed: state=%v err=%v", dotComHost, cloudEnv["state"], cloudErr)
		}
		for idx, callEnv := range cloudRunner.envs {
			joined := strings.Join(callEnv, "\n")
			if !strings.Contains(joined, "GH_TOKEN=ghp_cloud_tok") {
				t.Fatalf("%s call %d missing GH_TOKEN: %s", dotComHost, idx, joined)
			}
			if strings.Contains(joined, "GH_ENTERPRISE_TOKEN=") {
				t.Fatalf("%s call %d must unset GH_ENTERPRISE_TOKEN: %s", dotComHost, idx, joined)
			}
		}
	}
	ghesRunner := &scriptedRunner{t: t, run: func(name string, args []string) ([]byte, error) {
		if name == "gh" && strings.Contains(strings.Join(args, " "), "user --jq .login") {
			return []byte("symmetry-bot\n"), nil
		}
		return []byte(`{"id": 99, "commit_id": "` + testSubject + `", "user": {"login": "symmetry-bot"}}`), nil
	}}
	ghesEnv, ghesErr := Poster{Runner: ghesRunner, Journal: openTestJournal(t), GitHubHost: "git.corp.example", GitHubToken: "ghp_ghes_tok"}.Submit(context.Background(), PosterSubmission{
		TaskID:               testTaskID,
		ActionKey:            "prreview:submit:ghes0001",
		AdmissionDisposition: DispositionFresh,
		Provider:             ProviderGitHub,
		Repository:           "acme/widgets",
		ExpectedActor:        "symmetry-bot",
		Number:               12,
		CommitOID:            testSubject,
		Body:                 "GHES review.",
	})
	if ghesErr != nil || ghesEnv["state"] != StateSucceeded {
		t.Fatalf("GHES submit failed: state=%v err=%v", ghesEnv["state"], ghesErr)
	}
	for idx, callEnv := range ghesRunner.envs {
		joined := strings.Join(callEnv, "\n")
		if !strings.Contains(joined, "GH_ENTERPRISE_TOKEN=ghp_ghes_tok") {
			t.Fatalf("GHES call %d missing GH_ENTERPRISE_TOKEN: %s", idx, joined)
		}
		if strings.Contains(joined, "GH_TOKEN=") {
			t.Fatalf("GHES call %d must unset GH_TOKEN: %s", idx, joined)
		}
	}
}

func TestPosterRejectsUnboundSubmissions(t *testing.T) {
	poster := Poster{Runner: &scriptedRunner{t: t}}
	if _, err := poster.Submit(context.Background(), PosterSubmission{
		TaskID: testTaskID, ActionKey: testReviewAction, Provider: ProviderGitHub, Repository: "acme/widgets", Number: 1, CommitOID: "bad", Body: "x",
	}); err == nil {
		t.Fatal("expected invalid commit oid rejection")
	}
	if _, err := poster.Submit(context.Background(), PosterSubmission{
		TaskID: testTaskID, ActionKey: testReviewAction, Provider: ProviderAzureDevOps, Organization: "acme", Project: "core", RepositoryID: "repo-1", Number: 1, CommitOID: testSubject, IterationID: 0, Body: "x",
	}); err == nil {
		t.Fatal("expected missing Azure iteration rejection")
	}
}

func validatePublicationEnvelope(t *testing.T, env map[string]any) {
	t.Helper()
	validator, err := contracts.NewValidator()
	if err != nil {
		t.Fatalf("new validator: %v", err)
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if err := validator.Validate("gdd-publication-result", generic); err != nil {
		t.Fatalf("envelope failed schema validation: %v\n%s", err, raw)
	}
}
