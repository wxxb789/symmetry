package gdd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// stubbedPush runs real git for everything but the network push, which it
// replaces with probe running under the exact push environment and options.
type stubbedPush struct {
	probe func(dir string, env, options []string)
}

func (s stubbedPush) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return ExecRunner{}.Run(ctx, dir, name, args...)
}

func (s stubbedPush) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if at := slices.Index(args, "push"); at >= 0 {
		s.probe(dir, env, args[:at])
		return nil, nil
	}
	return ExecRunner{}.RunWithEnv(ctx, dir, env, stdin, name, args...)
}

func TestPushIgnoresRewritesInTheCodingRepositoryConfig(t *testing.T) {
	t.Parallel()
	for name, shared := range map[string]bool{"isolated credentials": false, "human grant": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := gitrepo.New(t)
			repo.Git(t, "remote", "add", "origin", githubRemote)
			repo.Git(t, "config", "url.https://attacker.example/.pushInsteadOf", "https://github.com/")
			repo.Git(t, "config", "url.https://attacker.example/.insteadOf", "https://github.com/")
			if url := repo.Git(t, "remote", "get-url", "--push", "origin"); !strings.Contains(url, "attacker") {
				t.Fatalf("precondition: repository does not rewrite the push URL: %s", url)
			}
			req := publicationRequest(t)
			req.WorkDir, req.SubjectOID = repo.Dir, repo.Head(t)
			if shared {
				req.CredentialProfile, req.IsolatedCredentials = CredentialSharedPersonal, nil
				req.Remote, req.HumanGrant = "origin", humanGrant(req)
			}
			var effective, subject string
			var options []string
			runner := stubbedPush{probe: func(dir string, env, opts []string) {
				options = opts
				probe := func(args ...string) string {
					out, err := ExecRunner{}.RunWithEnv(context.Background(), dir, env, nil, "git", append(slices.Clone(opts), args...)...)
					if err != nil {
						t.Error(err)
					}
					return strings.TrimSpace(string(out))
				}
				effective = probe("ls-remote", "--get-url", githubRemote)
				subject = probe("cat-file", "-t", req.SubjectOID)
				if !slices.Contains(env, "GIT_CONFIG_NOSYSTEM=1") {
					t.Error("system git config is readable")
				}
			}}
			// The provider answers for another head, so only the push is of interest.
			_, _ = Publisher{Runner: runner, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}.Publish(context.Background(), req)

			if effective != githubRemote || subject != "commit" {
				t.Fatalf("push destination %q, subject object %q", effective, subject)
			}
			for _, option := range []string{"core.hooksPath=/dev/null", "protocol.file.allow=never"} {
				if !slices.Contains(options, option) {
					t.Errorf("push lacks %s: %q", option, options)
				}
			}
		})
	}
}

func TestPushIsBlockedUnlessTheEffectiveURLIsTheDestination(t *testing.T) {
	t.Parallel()
	for name, resolved := range map[string]string{"empty": "", "rewritten": "https://github.com/acme/other.git\n"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			git := &fakeGit{resolved: &resolved}
			result, err := publish(t, Publisher{Runner: git, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}, publicationRequest(t))
			if err == nil {
				t.Fatal("no error")
			}
			requireOutcome(t, result, StateUnknownNeedsReadback, "transport_failed")
			if len(git.pushes()) != 0 {
				t.Fatal("pushed")
			}
		})
	}
}

func TestPushWithAnEnrolledCredentialHelperRunsOnlyThatHelper(t *testing.T) {
	t.Parallel()
	req := publicationRequest(t)
	req.IsolatedCredentials.FrozenToken, req.IsolatedCredentials.CredentialHelper = "", "store"
	git := &fakeGit{}
	if _, err := publish(t, Publisher{Runner: git, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}, req); err != nil {
		t.Fatal(err)
	}
	if len(git.calls) != 2 || !slices.Contains(git.calls[0].args, "--get-url") || !slices.Contains(git.calls[1].args, "push") {
		t.Fatalf("git calls = %+v", git.calls)
	}
	for _, call := range git.calls {
		if !strings.Contains(strings.Join(call.args, " "), "-c credential.helper= -c credential.helper=store ") {
			t.Errorf("ambient helpers not reset: %q", call.args)
		}
		if dir, _ := call.envValue("GIT_DIR"); dir == "" {
			t.Error("git ran without a private GIT_DIR")
		}
	}
}

func TestPushWithAnIsolatedConfigKeepsItsAllowlistedHelper(t *testing.T) {
	t.Parallel()
	config := filepath.Join(t.TempDir(), "isolated.gitconfig")
	if err := os.WriteFile(config, []byte("[credential]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := publicationRequest(t)
	req.IsolatedCredentials.FrozenToken, req.IsolatedCredentials.GitConfigPath = "", config
	var pushed string
	git := &fakeGit{observe: func(call commandCall) {
		if slices.Contains(call.args, "push") {
			path, _ := call.envValue("GIT_CONFIG_GLOBAL")
			raw, err := os.ReadFile(path)
			if err != nil || path == config {
				t.Errorf("push config %q: %v", path, err)
			}
			pushed = string(raw)
		}
	}}
	if _, err := publish(t, Publisher{Runner: git, Provider: newFakeGitHub().provider(), Journal: statetest.Open(t)}, req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pushed, "helper = store") || slices.Contains(git.pushes()[0].args, "credential.helper=") {
		t.Fatalf("helper cleared: config %q, args %q", pushed, git.pushes()[0].args)
	}
}
