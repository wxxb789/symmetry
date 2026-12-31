package gdd

import (
	"context"
	"testing"
)

const posterGUID = "6f9b9af3-6b1a-4f1e-8a7e-1f0d9c0a1b2c"

func TestPosterWithTheWrongPrincipalNeverPosts(t *testing.T) {
	t.Parallel()
	t.Run("github login", func(t *testing.T) {
		t.Parallel()
		cli := newFakeCLI()
		cli.login = "someone"
		envelope, _, err := submit(t, newPoster(t, cli, nil), githubSubmission())
		if err == nil || envelope["state"] != StateAbortedBeforeSend || cli.posts != 0 {
			t.Fatalf("envelope = %v, err = %v, posts %d", envelope, err, cli.posts)
		}
	})
	for name, principal := range map[string]map[string]any{
		"azure other user":         {"uniqueName": "someone"},
		"azure display name alone": {"displayName": posterActor},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			azure := newFakeAzureThreads()
			azure.principal = principal
			envelope, _, err := submit(t, newPoster(t, newFakeCLI(), azure), azureSubmission())
			if err == nil || envelope["state"] != StateAbortedBeforeSend || len(azure.posted) != 0 {
				t.Fatalf("envelope = %v, err = %v, posts %d", envelope, err, len(azure.posted))
			}
		})
	}
}

func TestUnverifiedReviewAcknowledgementIsNotSuccess(t *testing.T) {
	t.Parallel()
	author := map[string]any{"uniqueName": posterActor}
	tests := []struct {
		name   string
		review map[string]any // github answer
		thread map[string]any // azure answer
		state  string
	}{
		{name: "github without commit_id", review: map[string]any{"id": 11, "user": map[string]any{"login": posterActor}}, state: StateUnknownNeedsReadback},
		{name: "github other commit", review: map[string]any{"id": 11, "commit_id": movedOID, "user": map[string]any{"login": posterActor}}, state: StateFailed},
		{name: "github without author", review: map[string]any{"id": 11, "commit_id": subjectOID}, state: StateUnknownNeedsReadback},
		{name: "github other author", review: map[string]any{"id": 11, "commit_id": subjectOID, "user": map[string]any{"login": "someone"}}, state: StateUnknownNeedsReadback},
		{name: "azure without iteration", thread: azureThread(author, 0), state: StateUnknownNeedsReadback},
		{name: "azure other iteration", thread: azureThread(author, 2), state: StateUnknownNeedsReadback},
		{name: "azure display name alone", thread: azureThread(map[string]any{"displayName": posterActor}, 3), state: StateUnknownNeedsReadback},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cli, azure, sub := newFakeCLI(), newFakeAzureThreads(), githubSubmission()
			cli.review = test.review
			if test.thread != nil {
				azure.thread, sub = test.thread, azureSubmission()
			}
			envelope, receipt, err := submit(t, newPoster(t, cli, azure), sub)
			if err == nil || envelope["state"] != test.state || receipt["verified_head_oid"] != false || receipt["verification"] != "none" {
				t.Fatalf("envelope = %v, err = %v", envelope, err)
			}
		})
	}
}

func TestAzureGUIDPosterIsRecognisedBesideItsUniqueName(t *testing.T) {
	t.Parallel()
	azure := newFakeAzureThreads()
	author := map[string]any{"uniqueName": "bot@acme.example", "id": posterGUID}
	azure.principal, azure.thread = author, azureThread(author, 3)
	sub := azureSubmission()
	sub.ExpectedActor = posterGUID
	envelope, receipt, err := submit(t, newPoster(t, newFakeCLI(), azure), sub)
	if err != nil || envelope["state"] != StateSucceeded || receipt["actor"] != posterGUID {
		t.Fatalf("envelope = %v, err = %v", envelope, err)
	}
}

func TestPosterRejectsUnboundSubmissions(t *testing.T) {
	t.Parallel()
	for name, sub := range map[string]PosterSubmission{
		"invalid commit":          func() PosterSubmission { s := githubSubmission(); s.CommitOID = "HEAD"; return s }(),
		"azure without iteration": func() PosterSubmission { s := azureSubmission(); s.IterationID = 0; return s }(),
	} {
		cli, azure := newFakeCLI(), newFakeAzureThreads()
		if _, err := newPoster(t, cli, azure).Submit(context.Background(), sub); err == nil {
			t.Errorf("%s was accepted", name)
		}
		if len(cli.calls) != 0 || azure.requests != 0 {
			t.Errorf("%s reached the provider", name)
		}
	}
}
