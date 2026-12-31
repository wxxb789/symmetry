package gdd

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestGitHubReviewIsBoundToTheReviewedCommit(t *testing.T) {
	t.Parallel()
	cli := newFakeCLI()
	envelope, receipt, err := submit(t, newPoster(t, cli, nil), githubSubmission())
	if err != nil {
		t.Fatal(err)
	}
	if envelope["state"] != StateSucceeded || receipt["verification"] != "commit_bound" || receipt["review_id"] != 11 || receipt["actor"] != posterActor {
		t.Fatalf("envelope = %v", envelope)
	}

	if len(cli.calls) != 2 || !slices.Contains(cli.calls[0].args, "user") {
		t.Fatalf("want a principal check then the POST, got %+v", cli.calls)
	}
	for _, call := range cli.calls {
		if token, _ := call.envValue("GH_TOKEN"); token != posterToken || !strings.HasPrefix(strings.Join(call.args, " "), "api --hostname github.com ") {
			t.Errorf("call not pinned to host and token: %q", call.args)
		}
	}
	post := cli.calls[1]
	var sent map[string]string
	if err := json.Unmarshal([]byte(post.stdin), &sent); err != nil {
		t.Fatal(err)
	}
	if sent["event"] != "COMMENT" || sent["commit_id"] != subjectOID || sent["body"] != "<!-- symmetry-action-key: "+actionKey+" -->\n\nLooks good." {
		t.Fatalf("payload = %v", sent)
	}
	if strings.Contains(strings.Join(post.args, " "), "Looks good.") {
		t.Fatalf("review body in argv: %q", post.args)
	}
}

func TestLostReviewResponseIsReadBackAndNeverPostedTwice(t *testing.T) {
	t.Parallel()
	cli := newFakeCLI()
	cli.loseAck = true
	poster := newPoster(t, cli, nil)
	envelope, _, err := submit(t, poster, githubSubmission())
	if err == nil || envelope["state"] != StateUnknownNeedsReadback {
		t.Fatalf("envelope = %v, err = %v", envelope, err)
	}
	for range 2 {
		envelope, receipt, err := submit(t, poster, githubSubmission())
		if err != nil || envelope["state"] != StateAlreadyIssued || receipt["review_id"] != 11 {
			t.Fatalf("envelope = %v, err = %v", envelope, err)
		}
	}
	if cli.posts != 1 {
		t.Fatalf("posts = %d", cli.posts)
	}
}

func TestPinnedGitHubTokenVariableFollowsTheHost(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ambient")
	for host, dotcom := range map[string]bool{
		"github.com": true, "acme.ghe.com": true, "github.localhost": true,
		"github.acme.internal": false, "ghe.com": false,
	} {
		pinned := commandCall{env: Poster{GitHubHost: host, GitHubToken: posterToken}.githubPinnedEnv()}
		want, other := "GH_ENTERPRISE_TOKEN", "GH_TOKEN"
		if dotcom {
			want, other = other, want
		}
		if value, _ := pinned.envValue(want); value != posterToken {
			t.Errorf("%s: %s = %q", host, want, value)
		}
		if value, present := pinned.envValue(other); present {
			t.Errorf("%s: %s = %q", host, other, value)
		}
	}
}
