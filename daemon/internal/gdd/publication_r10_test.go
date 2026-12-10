package gdd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestPublishTokenAttestedSendsOnlyFrozenAuthHeaderAndRejectsSSH verifies P1-04 end-to-end
// using native Git against a loopback HTTP server:
//
//	(a) a GitConfigPath containing `http.extraHeader = Authorization: Basic config-fixture`
//	    (plus `[credential]` helper) MUST be stripped so native Git sends EXACTLY ONE
//	    Authorization header carrying ONLY the frozen attested token;
//	(b) an SSH remote (`git@github.com:acme/widgets.git` and `ssh://...`) under a
//	    token-attested isolated profile MUST fail closed to `human_confirmation_required`
//	    AND `runSanitizedBarePush` sets `protocol.ssh.allow=never`.
func TestPublishTokenAttestedSendsOnlyFrozenAuthHeaderAndRejectsSSH(t *testing.T) {
	const frozenTok = "ghp_r10_frozen_exclusive_tok_1234"
	tokSum := sha256.Sum256([]byte(frozenTok))
	tokFP := hex.EncodeToString(tokSum[:])
	tokFile := filepath.Join(t.TempDir(), "isolated.token")
	if err := os.WriteFile(tokFile, []byte(frozenTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Config with BOTH http.extraHeader and [credential] helper that must NEVER leak!
	poisonedCfg := filepath.Join(t.TempDir(), "poisoned-isolated.gitconfig")
	cfgBody := "[user]\n\tname = Symmetry Bot\n\temail = bot@acme.com\n" +
		"[credential]\n\thelper = /usr/local/bin/must-not-run\n" +
		"[http]\n\textraHeader = Authorization: Basic config-fixture\n" +
		"\tsslVerify = false\n"
	if err := os.WriteFile(poisonedCfg, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a minimal local source Git repo with one commit so `git push` actually talks HTTP.
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		out, err := (ExecRunner{}).Run(context.Background(), repoDir, "git", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")
	subjectOID := runGit("rev-parse", "HEAD")

	// Loopback HTTPS server using httptest.NewTLSServer capturing EVERY Authorization header
	// sent by native `git push`!
	var (
		mu          sync.Mutex
		authHeaders [][]string
	)
	gitHTTPS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hdrs := append([]string(nil), r.Header.Values("Authorization")...)
		authHeaders = append(authHeaders, hdrs)
		mu.Unlock()
		// Respond 401/403 after recording headers so git exits promptly without needing smart-http backend.
		w.WriteHeader(http.StatusForbidden)
	}))
	defer gitHTTPS.Close()

	// Rewrite ONLY the destination URL in the native git push command to target our
	// loopback HTTPS server while preserving the exact sanitized env and args built by
	// `runSanitizedBarePush` (including GIT_CONFIG_GLOBAL -> allowlisted.gitconfig,
	// GIT_CONFIG_COUNT/KEY_0/VALUE_0, and `-c protocol.ssh.allow=never`!).
	var capturedPushArgs []string
	loopbackRunner := &execSpyRunner{
		interceptPush: func(dir string, env []string, args []string) ([]byte, error) {
			capturedPushArgs = append([]string(nil), args...)
			rewritten := make([]string, len(args))
			copy(rewritten, args)
			for i, a := range rewritten {
				if a == "https://github.com/acme/widgets.git" {
					rewritten[i] = gitHTTPS.URL + "/acme/widgets.git"
				}
			}
			return (ExecRunner{}).RunWithEnv(context.Background(), dir, env, nil, "git", rewritten...)
		},
	}

	cfg := &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		AttestedProvider:           ProviderGitHub,
		AttestedPrincipal:          "symmetry-bot",
		AttestedFingerprint:        tokFP,
		Provider:                   ProviderGitHub,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		GitConfigPath:              poisonedCfg,
		TokenFilePath:              tokFile,
		FrozenToken:                frozenTok,
	}
	req := request(t, ProviderGitHub)
	req.WorkDir = repoDir
	req.SubjectOID = subjectOID
	req.IsolatedCredentials = cfg

	// Execute real `runSanitizedBarePush` (which runs real `git ls-remote --get-url`, then our
	// loopback HTTPS `git push` with the EXACT sanitized config/env/args).
	_ = runSanitizedBarePush(context.Background(), loopbackRunner, req, SanitizedIsolatedGitEnv(cfg), cfg, cfg.RemoteURL, subjectOID, "refs/heads/"+req.Branch)

	if !strings.Contains(strings.Join(capturedPushArgs, " "), "protocol.ssh.allow=never") {
		t.Fatalf("expected protocol.ssh.allow=never in token-attested push args, got %v", capturedPushArgs)
	}
	mu.Lock()
	gotHeaders := append([][]string(nil), authHeaders...)
	mu.Unlock()
	if len(gotHeaders) == 0 {
		t.Fatal("expected native git push to hit loopback HTTPS server")
	}
	wantAuth := "basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+frozenTok))
	for i, hdrs := range gotHeaders {
		if len(hdrs) != 1 {
			t.Fatalf("request %d sent %d Authorization headers (want EXACTLY 1): %v", i, len(hdrs), hdrs)
		}
		if strings.Contains(hdrs[0], "config-fixture") {
			t.Fatalf("request %d leaked config-fixture Authorization header: %v", i, hdrs)
		}
		if hdrs[0] != wantAuth {
			t.Fatalf("request %d Authorization = %q, want %q", i, hdrs[0], wantAuth)
		}
	}

	// (b) SSH remotes (`git@github.com:acme/widgets.git` and `ssh://git@github.com/acme/widgets.git`)
	// under a token-attested isolated profile MUST fail closed to `human_confirmation_required`!
	for _, sshRemote := range []string{
		"git@github.com:acme/widgets.git",
		"ssh://git@github.com/acme/widgets.git",
	} {
		sshReq := request(t, ProviderGitHub)
		sshReq.WorkDir = repoDir
		sshReq.SubjectOID = subjectOID
		sshReq.IsolatedCredentials = &IsolatedCredentialConfig{
			EnrolledAutomationInstance: true,
			ControlVerifiedCustody:     true,
			AttestedProvider:           ProviderGitHub,
			AttestedPrincipal:          "symmetry-bot",
			AttestedFingerprint:        tokFP,
			Provider:                   ProviderGitHub,
			Principal:                  "symmetry-bot",
			RemoteURL:                  sshRemote,
			TokenFilePath:              tokFile,
			FrozenToken:                frozenTok,
		}
		pub := Publisher{
			Runner:   &scriptedRunner{t: t},
			Provider: &GitHubProvider{BaseURL: "http://127.0.0.1:1", Token: "tok", VerifyPrincipal: true},
			Journal:  openTestJournal(t),
		}
		res, err := pub.Publish(context.Background(), sshReq)
		if err != nil {
			t.Fatalf("ssh remote %q unexpected error: %v", sshRemote, err)
		}
		if res.State != StateFailed || res.Receipt["outcome"] != "human_confirmation_required" {
			t.Fatalf("ssh remote %q under token-attested profile MUST fail closed to human_confirmation_required, got %+v", sshRemote, res)
		}
	}
}

// TestPublishRejectsGitHTTPRedirectToAlternateRepo verifies R11-P1-02 end-to-end using
// native Git over TLS loopback: serving HTTP 302 from the authorized TLS repository path
// to a second TLS repository path on the same origin MUST fail `Publish` AND send 0 HTTP
// requests to the redirected path (enforced by `-c http.followRedirects=false` on both
// isolated and shared-grant exact-destination pushes).
func TestPublishRejectsGitHTTPRedirectToAlternateRepo(t *testing.T) {
	const frozenTok = "ghp_r11_redirect_guard_tok_5678"
	tokSum := sha256.Sum256([]byte(frozenTok))
	tokFP := hex.EncodeToString(tokSum[:])
	tokFile := filepath.Join(t.TempDir(), "isolated.token")
	if err := os.WriteFile(tokFile, []byte(frozenTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tlsCfg := filepath.Join(t.TempDir(), "tls.gitconfig")
	if err := os.WriteFile(tlsCfg, []byte("[http]\n\tsslVerify = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		out, err := (ExecRunner{}).Run(context.Background(), repoDir, "git", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("redirect-test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")
	subjectOID := runGit("rev-parse", "HEAD")

	var (
		mu               sync.Mutex
		authorizedHits   int
		redirectedHits   int
		capturedPushArgs []string
	)
	var gitHTTPS *httptest.Server
	gitHTTPS = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/acme/widgets.git") {
			authorizedHits++
			target := gitHTTPS.URL + "/evil/other-repo.git" + strings.TrimPrefix(r.URL.Path, "/acme/widgets.git")
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/evil/other-repo.git") {
			redirectedHits++
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer gitHTTPS.Close()

	loopbackRunner := &execSpyRunner{
		interceptPush: func(dir string, env []string, args []string) ([]byte, error) {
			capturedPushArgs = append([]string(nil), args...)
			rewritten := make([]string, len(args))
			copy(rewritten, args)
			for i, a := range rewritten {
				if a == "https://github.com/acme/widgets.git" {
					rewritten[i] = gitHTTPS.URL + "/acme/widgets.git"
				}
			}
			return (ExecRunner{}).RunWithEnv(context.Background(), dir, env, nil, "git", rewritten...)
		},
	}

	// Stub REST API returning the matching active principal so Publish reaches real git push.
	restAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/user" {
			_, _ = w.Write([]byte(`{"login":"symmetry-bot"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer restAPI.Close()

	req := request(t, ProviderGitHub)
	req.WorkDir = repoDir
	req.SubjectOID = subjectOID
	req.CredentialProfile = CredentialIsolated
	req.IsolatedCredentials = &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true,
		ControlVerifiedCustody:     true,
		AttestedProvider:           ProviderGitHub,
		AttestedPrincipal:          "symmetry-bot",
		AttestedFingerprint:        tokFP,
		Provider:                   ProviderGitHub,
		Principal:                  "symmetry-bot",
		RemoteURL:                  "https://github.com/acme/widgets.git",
		GitConfigPath:              tlsCfg,
		TokenFilePath:              tokFile,
		FrozenToken:                frozenTok,
	}

	pub := Publisher{
		Runner:   loopbackRunner,
		Provider: &GitHubProvider{BaseURL: restAPI.URL, Token: frozenTok, VerifyPrincipal: true},
		Journal:  openTestJournal(t),
	}
	res, err := pub.Publish(context.Background(), req)
	if err == nil {
		t.Fatalf("expected Publish to fail on HTTP 302 redirect, got res=%+v", res)
	}
	if res.State != StateUnknownNeedsReadback || res.Receipt["outcome"] != "transport_failed" {
		t.Fatalf("expected transport_failed / unknown_needs_readback on redirected push, got res=%+v", res)
	}
	if !strings.Contains(strings.Join(capturedPushArgs, " "), "http.followRedirects=false") {
		t.Fatalf("expected -c http.followRedirects=false in push args, got %v", capturedPushArgs)
	}

	mu.Lock()
	gotAuthHits := authorizedHits
	gotRedirHits := redirectedHits
	mu.Unlock()
	if gotAuthHits == 0 {
		t.Fatal("expected native git push to contact the authorized TLS path")
	}
	if gotRedirHits != 0 {
		t.Fatalf("native git push MUST NOT follow HTTP 302 redirect: redirected path received %d request(s)", gotRedirHits)
	}
}
