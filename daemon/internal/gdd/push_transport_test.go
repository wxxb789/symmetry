package gdd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// loopbackPush sends the push that was built for the authorized destination to a
// local server instead, keeping its environment and options.
type loopbackPush struct{ url string }

func (l loopbackPush) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return ExecRunner{}.Run(ctx, dir, name, args...)
}

func (l loopbackPush) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if at := slices.Index(args, "push"); at >= 0 {
		args = slices.Clone(args)
		args[at+1] = l.url
	}
	return ExecRunner{}.RunWithEnv(ctx, dir, env, stdin, name, args...)
}

type gitServer struct {
	*httptest.Server
	mu      sync.Mutex
	headers [][]string
}

// newGitServer records the Authorization headers of each request and answers
// with status, so native git gives up at once.
func newGitServer(t *testing.T, status int, location string) *gitServer {
	t.Helper()
	server := &gitServer{}
	server.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.mu.Lock()
		server.headers = append(server.headers, r.Header.Values("Authorization"))
		server.mu.Unlock()
		if location != "" {
			w.Header().Set("Location", location+r.URL.RequestURI())
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *gitServer) received() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.headers)
}

func TestNativePushSendsOnlyTheFrozenTokenAndFollowsNoRedirect(t *testing.T) {
	t.Parallel()
	repo := gitrepo.New(t)
	// The config tries to add a second credential; TLS checks are off for loopback.
	config := writeConfig(t, "[credential]\n\thelper = must-not-run\n[http]\n\textraHeader = Authorization: Basic config-header\n\tsslVerify = false\n")
	elsewhere := newGitServer(t, http.StatusForbidden, "")
	destination := newGitServer(t, http.StatusFound, elsewhere.URL)

	req := publicationRequest(t)
	req.WorkDir, req.SubjectOID = repo.Dir, repo.Head(t)
	req.IsolatedCredentials.GitConfigPath = config
	cfg := req.IsolatedCredentials
	err := runSanitizedBarePush(context.Background(), loopbackPush{destination.URL + "/acme/widgets.git"}, req,
		SanitizedIsolatedGitEnv(cfg), cfg, githubRemote, req.SubjectOID, "refs/heads/"+req.Branch)
	if err == nil {
		t.Fatal("push through a redirect succeeded")
	}

	received := destination.received()
	if len(received) == 0 {
		t.Fatalf("push never reached the destination: %v", err)
	}
	want := isolatedGitAuthHeader(ProviderGitHub, frozenToken)[len("AUTHORIZATION: "):]
	for _, headers := range received {
		if len(headers) != 1 || headers[0] != want {
			t.Fatalf("Authorization headers = %q, want only %q", headers, want)
		}
	}
	if redirected := elsewhere.received(); len(redirected) != 0 {
		t.Fatalf("redirect was followed %d times", len(redirected))
	}
}

func TestTokenPublicationNeverUsesSSH(t *testing.T) {
	t.Parallel()
	for _, remote := range []string{"git@github.com:acme/widgets.git", "ssh://git@github.com/acme/widgets.git"} {
		git := &fakeGit{}
		req := publicationRequest(t)
		req.IsolatedCredentials.RemoteURL = remote
		result, err := publish(t, Publisher{Runner: git, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}, req)
		if err != nil {
			t.Fatal(err)
		}
		requireOutcome(t, result, StateFailed, "human_confirmation_required")
		if len(git.calls) != 0 {
			t.Fatalf("%s: git ran", remote)
		}
	}
	git := &fakeGit{}
	if _, err := publish(t, Publisher{Runner: git, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}, publicationRequest(t)); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(git.pushes()[0].args, "protocol.ssh.allow=never") {
		t.Fatalf("push args = %q", git.pushes()[0].args)
	}
}
