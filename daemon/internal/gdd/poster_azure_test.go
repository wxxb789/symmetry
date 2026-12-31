package gdd

import (
	"slices"
	"strings"
	"testing"
)

func TestAzureReviewIsAThreadOnTheReviewedIteration(t *testing.T) {
	t.Parallel()
	cli, azure := newFakeCLI(), newFakeAzureThreads()
	envelope, receipt, err := submit(t, newPoster(t, cli, azure), azureSubmission())
	if err != nil {
		t.Fatal(err)
	}
	if envelope["state"] != StateSucceeded || receipt["verification"] != "iteration_bound" || receipt["iteration_id"] != 3 || receipt["review_id"] != 21 {
		t.Fatalf("envelope = %v", envelope)
	}
	if len(cli.calls) != 1 || cli.calls[0].name != "az" || !slices.Contains(cli.calls[0].args, "get-access-token") {
		t.Fatalf("token commands = %+v", cli.calls)
	}
	post := azure.posted[0]
	want := "https://dev.azure.com/acme/platform/_apis/git/repositories/repo-1/pullRequests/7/threads?api-version=7.1"
	if post.URL.String() != want || post.Header.Get("authorization") != "Bearer azure-bearer" {
		t.Fatalf("POST %s with %q", post.URL, post.Header.Get("authorization"))
	}
	if !strings.Contains(azure.bodies[0], `"secondComparingIteration":3`) || !strings.Contains(azure.bodies[0], actionKey) {
		t.Fatalf("body = %s", azure.bodies[0])
	}
}

func TestAzureReviewRefusesPlainHTTPBeforeAcquiringAToken(t *testing.T) {
	t.Parallel()
	cli, azure := newFakeCLI(), newFakeAzureThreads()
	poster := newPoster(t, cli, azure)
	poster.AzureBaseURL = "http://dev.azure.example"
	envelope, _, err := submit(t, poster, azureSubmission())
	if err == nil || envelope["state"] != StateAbortedBeforeSend || cli.azTokens != 0 || azure.requests != 0 {
		t.Fatalf("envelope = %v, err = %v, tokens %d, requests %d", envelope, err, cli.azTokens, azure.requests)
	}
}
