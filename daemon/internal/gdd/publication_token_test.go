package gdd

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// fileTokenRequest publishes with a token file that Control attested.
func fileTokenRequest(t *testing.T) (PublicationRequest, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "publication.token")
	if err := os.WriteFile(path, []byte(frozenToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(frozenToken))
	req := publicationRequest(t)
	req.IsolatedCredentials.FrozenToken = ""
	req.IsolatedCredentials.TokenFilePath = path
	req.IsolatedCredentials.AttestedFingerprint = hex.EncodeToString(digest[:])
	return req, path
}

func TestPublishUsesOneFrozenTokenForTheProviderAndThePush(t *testing.T) {
	t.Parallel()
	req, path := fileTokenRequest(t)
	req.IsolatedCredentials.CredentialHelper = "store"
	github := newFakeGitHub()
	git := &fakeGit{observe: func(commandCall) {
		if err := os.WriteFile(path, []byte("rotated-token\n"), 0o600); err != nil {
			t.Error(err)
		}
	}}
	result, err := publish(t, Publisher{Runner: git, Provider: github.provider(), Journal: statetest.Open(t)}, req)
	if err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, result, StateSucceeded, "created")

	for _, authorization := range github.tokens {
		if authorization != "Bearer "+frozenToken {
			t.Fatalf("provider request used %q", authorization)
		}
	}
	push := git.pushes()[0]
	header, _ := push.envValue("GIT_CONFIG_VALUE_0")
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + frozenToken))
	if key, _ := push.envValue("GIT_CONFIG_KEY_0"); key != "http.extraHeader" || header != "AUTHORIZATION: basic "+encoded {
		t.Fatalf("push header = %q %q", key, header)
	}
	argv := strings.Join(push.args, " ")
	if strings.Contains(argv, frozenToken) || strings.Contains(argv, encoded) {
		t.Fatalf("token in argv: %s", argv)
	}
	if !slices.Contains(push.args, "credential.helper=") || slices.Contains(push.args, "credential.helper=store") {
		t.Fatalf("a credential helper can override the token: %s", argv)
	}
}

func TestPublishChecksTheTokenPrincipalBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	for login, allowed := range map[string]bool{botLogin: true, "someone-else": false} {
		t.Run(login, func(t *testing.T) {
			t.Parallel()
			git, github := &fakeGit{}, newFakeGitHub()
			github.login = login
			req, _ := fileTokenRequest(t)
			result, err := publish(t, Publisher{Runner: git, Provider: github.provider(), Journal: statetest.Open(t)}, req)
			if err != nil {
				t.Fatal(err)
			}
			writes := 0
			if allowed {
				requireOutcome(t, result, StateSucceeded, "created")
				writes = 1
			} else {
				requireOutcome(t, result, StateFailed, "human_confirmation_required")
			}
			if len(git.pushes()) != writes || github.posts != writes {
				t.Fatalf("pushes %d, creates %d, want %d each", len(git.pushes()), github.posts, writes)
			}
		})
	}
}

func TestPublishRejectsATokenThatDiffersFromTheAttestedFingerprint(t *testing.T) {
	t.Parallel()
	git, github := &fakeGit{}, newFakeGitHub()
	req, path := fileTokenRequest(t)
	if err := os.WriteFile(path, []byte("another-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := publish(t, Publisher{Runner: git, Provider: github.provider(), Journal: statetest.Open(t)}, req)
	if err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, result, StateFailed, "human_confirmation_required")
	if len(git.calls) != 0 || github.requests != 0 {
		t.Fatalf("side effects: git %d, provider %d", len(git.calls), github.requests)
	}
}
