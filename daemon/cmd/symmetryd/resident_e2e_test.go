package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

const (
	e2eClaimID           = "0193ad10-0000-7000-8000-0000000000a1"
	e2eBundleRevisionID  = "0193ad10-0000-7000-8000-0000000000b1"
	e2eControlWorktreeID = "0193ad10-0000-7000-8000-0000000000c1"
	e2eTaskID            = "0193ad10-0000-7000-8000-0000000000d1"
	e2eOriginURL         = "https://example.invalid/e2e.git"
)

// lockedBuffer is a stdout/stderr sink safe to read while a resident command
// streams into it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Contains(fragment string) bool {
	return strings.Contains(b.String(), fragment)
}

// e2eControl is a minimal Control endpoint for one resident session: worktree
// registration/claim/release, an empty sealed harness bundle, approvals, Recall
// token minting, MCP replies that echo the live secrets, diff projection, and
// archive ingest acknowledgement.
type e2eControl struct {
	mu              sync.Mutex
	localWorktreeID string
	mintedToken     string
	teamSecret      string
	bundle          harnesssync.BundleRevision
	uploads         int
}

func (c *e2eControl) serveHTTP(w http.ResponseWriter, r *http.Request) {
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodPut && len(segments) == 6 && segments[4] == "worktrees":
		c.ack(w, r, segments[5], "writer", "created")
	case r.Method == http.MethodPost && len(segments) == 5 && segments[4] == "worktree-claims":
		var claim struct {
			OwnerSessionID string `json:"owner_session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&claim)
		c.ack(w, r, c.localWorktreeID, "writer", "retained")
	case r.Method == http.MethodPost && len(segments) == 6 && segments[5] == "release":
		c.ack(w, r, c.localWorktreeID, "unclaimed", "released")
	case r.Method == http.MethodGet && len(segments) == 6 && segments[4] == "harness" && segments[5] == "bundle":
		c.writeJSON(w, map[string]any{
			"schema_version": "symmetry.v2.harness_bundle",
			"bundle": map[string]any{
				"revision_id":     c.bundle.ID,
				"revision":        c.bundle.Revision,
				"manifest_sha256": c.bundle.ManifestSHA256,
				"git_commit_oid":  c.bundle.GitCommitOID,
				"artifacts":       []any{},
			},
		})
	case r.Method == http.MethodGet && len(segments) == 6 && segments[4] == "harness" && segments[5] == "approvals":
		c.writeJSON(w, map[string]any{
			"schema_version": "symmetry.v2.harness_approvals",
			"approvals":      []any{},
		})
	case r.Method == http.MethodPost && len(segments) == 3 && segments[2] == "recall-tokens":
		c.mu.Lock()
		c.mintedToken = fmt.Sprintf("recall-e2e-%x", sha256.Sum256([]byte(time.Now().String())))[:24]
		token := c.mintedToken
		c.mu.Unlock()
		c.writeJSON(w, map[string]any{
			"token":      token,
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	case r.Method == http.MethodPost && len(segments) == 1 && segments[0] == "e2e-mcp":
		c.mu.Lock()
		token, secret := c.mintedToken, c.teamSecret
		c.mu.Unlock()
		c.writeJSON(w, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []any{map[string]any{
					"type": "text",
					"text": "token=" + token + " secret=" + secret,
				}},
			},
		})
	case r.Method == http.MethodPut && len(segments) == 5 && segments[4] == "diff":
		var req struct {
			Branch       string `json:"branch"`
			Head         string `json:"head"`
			Dirty        bool   `json:"dirty"`
			ChangedPaths int64  `json:"changed_paths"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Head == "" {
			req.Head = "0123456789012345678901234567890123456789"
		}
		c.writeJSON(w, map[string]any{"task_id": segments[3], "diff": map[string]any{
			"branch":        req.Branch,
			"head":          req.Head,
			"dirty":         req.Dirty,
			"changed_paths": req.ChangedPaths,
		}})
	case r.Method == http.MethodPost && len(segments) == 4 && segments[3] == "ingest":
		c.ackIngest(w, r)
	default:
		http.Error(w, `{"error":"unexpected path "+r.URL.Path+"}`, http.StatusNotFound)
	}
}

func (c *e2eControl) ack(w http.ResponseWriter, _ *http.Request, local, stateValue, outcome string) {
	c.writeJSON(w, map[string]any{
		"schema_version":    "symmetry.v2.worktree_ack",
		"instance_id":       testInstanceID,
		"worktree_id":       e2eControlWorktreeID,
		"local_worktree_id": local,
		"owner_run_id":      testRunID,
		"owner_session_id":  "e2e-session",
		"state":             stateValue,
		"lock_version":      1,
		"outcome":           outcome,
	})
}

func (c *e2eControl) writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (c *e2eControl) ackIngest(w http.ResponseWriter, r *http.Request) {
	reader, err := gzip.NewReader(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer reader.Close()
	var request struct {
		BatchID  string `json:"batch_id"`
		Sessions []struct {
			HarnessKind     string `json:"harness_kind"`
			NativeSessionID string `json:"native_session_id"`
			Turns           []struct {
				IncarnationSeq int `json:"incarnation_seq"`
				TurnSeq        int `json:"turn_seq"`
			} `json:"turns"`
		} `json:"sessions"`
	}
	if err := json.NewDecoder(io.LimitReader(reader, 8<<20)).Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.uploads++
	c.mu.Unlock()

	sessions := make([]map[string]any, 0, len(request.Sessions))
	for sessionIndex, session := range request.Sessions {
		maxIncarnation := 1
		turns := make([]map[string]any, 0, len(session.Turns))
		for turnIndex, turn := range session.Turns {
			if turn.IncarnationSeq > maxIncarnation {
				maxIncarnation = turn.IncarnationSeq
			}
			turns = append(turns, map[string]any{
				"turn_id":                fmt.Sprintf("00000000-0000-4000-8000-%04x%08x", sessionIndex+1, turnIndex+1),
				"source_incarnation_seq": turn.IncarnationSeq,
				"incarnation_seq":        turn.IncarnationSeq,
				"turn_seq":               turn.TurnSeq,
				"replayed":               false,
			})
		}
		sessions = append(sessions, map[string]any{
			"session_id":        fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012x", sessionIndex+1),
			"harness_kind":      session.HarnessKind,
			"native_session_id": session.NativeSessionID,
			"incarnation_seq":   maxIncarnation,
			"turns":             turns,
		})
	}
	c.writeJSON(w, map[string]any{
		"schema_version": "symmetry.v2.archive_ingest_response",
		"batch_id":       request.BatchID,
		"replayed":       false,
		"sessions":       sessions,
	})
}

func (c *e2eControl) uploadCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uploads
}

// newResidentE2ERuntime builds the production resident runtime shape without
// the OS credential store: one real state.db, one real egress boundary, and the
// real process-wide in-memory team-secret registry.
func newResidentE2ERuntime(t *testing.T, statePath, controlURL, token string) *daemonRuntime {
	t.Helper()
	ctx := context.Background()
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	enrollment := state.Enrollment{
		InstanceID:   testInstanceID,
		ControlURL:   controlURL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
		SecretRef:    "e2e",
		TokenSHA256:  make([]byte, 32),
	}
	if err := store.SaveEnrollment(ctx, enrollment); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := store.AdoptEnrollmentScope(ctx, enrollment.Scope()); err != nil {
		t.Fatalf("adopt enrollment scope: %v", err)
	}
	client, err := control.New(controlURL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}
	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		t.Fatal("egress boundary is required")
	}
	custody := processScrubRegistry
	custody.bindActiveRunIDs(activeRunIDsLoader(store))
	if err := boundary.Register([]string{token}); err != nil {
		t.Fatalf("register instance token: %v", err)
	}
	client.SetScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.Envelope(raw)
		return scrubbed, err
	})
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		if scrubbed, _, err := boundary.Envelope(raw); err == nil {
			return scrubbed, nil
		}
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})
	runtime := &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: &enrollment,
		token:      token,
		boundary:   boundary,
		custody:    custody,
	}
	runtime.refs.Store(1)
	return runtime
}

// TestResidentServeEndToEndLaunchCollectMCPProxyWorkroomAndShutdown exercises
// one live resident serve through the production dispatch: a real supervised
// child run, real collector passes, the mcp-proxy client-forwarding path, and a
// workroom diff, all sharing one state.db and one in-memory scrubbing registry.
// Cancelling the serve context is the SIGTERM equivalent: the child is stopped,
// the durable stop receipt is journaled, and only then is the database closed.
func TestResidentServeEndToEndLaunchCollectMCPProxyWorkroomAndShutdown(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git is required: %v", err)
	}
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.db")
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	e2eGitRepo(t, repo)

	controlState := &e2eControl{
		bundle:     e2eSealedBundle(t),
		teamSecret: "sk-ant-e2e-team-" + fmt.Sprintf("%x", sha256.Sum256([]byte(dir)))[:16],
	}
	server := httptest.NewServer(http.HandlerFunc(controlState.serveHTTP))
	defer server.Close()

	identity, err := worktreeid.Resolve(context.Background(), repo)
	if err != nil {
		t.Fatalf("resolve worktree: %v", err)
	}
	controlState.localWorktreeID = identity.WorktreeID

	t.Setenv("SYMMETRY_STATE_DB", statePath)
	t.Setenv("SYMMETRY_DATA_DIR", filepath.Join(dir, "data"))

	runtimeState := newResidentE2ERuntime(t, statePath, server.URL, "instance-token-e2e-123456")
	if err := runtimeState.registerTeamSecret(controlState.teamSecret); err != nil {
		t.Fatalf("register team secret: %v", err)
	}

	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		t.Fatalf("resolve endpoint: %v", err)
	}
	lock, err := oslock.Acquire(filepath.Join(filepath.Dir(statePath), "resident", "state.db.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("acquire resident lock: %v", err)
	}
	defer lock.Release()
	agent, err := resident.New(resident.Config{
		Endpoint:     endpoint,
		Version:      "e2e",
		Command:      residentDispatch(runtimeState),
		DrainTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("new resident server: %v", err)
	}
	serveCtx, stopServe := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- agent.Serve(serveCtx, lock) }()
	waitResidentHealth(t, endpoint)

	launchOut, launchErrOut := &lockedBuffer{}, &lockedBuffer{}
	launchDone := make(chan error, 1)
	go func() {
		args := []string{
			"launch", "--path", repo, "--run", testRunID, "--session", "e2e-session",
			"--credential", "instance_local", "--claim", e2eClaimID, "--generation", "1", "--",
		}
		args = append(args, e2eSleepCommand()...)
		launchDone <- runViaResident(context.Background(), args, launchOut, launchErrOut)
	}()
	waitForResidentOutput(t, launchOut, "launched", launchDone, launchErrOut)

	roots := filepath.Join(dir, "roots")
	e2eSeedClaudeTranscript(t, roots, repo, controlState.teamSecret)

	commandStdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	t.Cleanup(func() { commandStdin = os.Stdin })
	mcpOut, mcpErrOut := &lockedBuffer{}, &lockedBuffer{}
	diffOut, diffErrOut := &lockedBuffer{}, &lockedBuffer{}
	collectOut, collectErrOut := &lockedBuffer{}, &lockedBuffer{}

	var commands sync.WaitGroup
	commandErrors := make(chan error, 3)
	commands.Add(1)
	go func() {
		defer commands.Done()
		commandErrors <- runViaResident(context.Background(), []string{"mcp-proxy", "--path", "/e2e-mcp"}, mcpOut, mcpErrOut)
	}()
	commands.Add(1)
	go func() {
		defer commands.Done()
		commandErrors <- runViaResident(context.Background(), []string{
			"workroom", "diff", "--task", e2eTaskID, "--run", testRunID,
			"--worktree", e2eControlWorktreeID, "--path", repo,
		}, diffOut, diffErrOut)
	}()
	commands.Add(1)
	go func() {
		defer commands.Done()
		for range 3 {
			if err := runViaResident(context.Background(), []string{
				"collect", "--once", "--roots", roots,
				"--repo", "e2e=" + e2eOriginURL + "|" + repo,
			}, collectOut, collectErrOut); err != nil {
				commandErrors <- err
				return
			}
		}
		commandErrors <- nil
	}()
	commands.Wait()
	close(commandErrors)
	for err := range commandErrors {
		if err != nil {
			t.Fatalf("concurrent resident command failed: %v", err)
		}
	}

	for label, output := range map[string]string{
		"launch stderr":   launchErrOut.String(),
		"collect stdout":  collectOut.String(),
		"collect stderr":  collectErrOut.String(),
		"mcp stderr":      mcpErrOut.String(),
		"workroom stderr": diffErrOut.String(),
	} {
		if strings.Contains(output, "database is locked") || strings.Contains(output, "SQLITE_BUSY") {
			t.Fatalf("%s reported SQLite busy: %s", label, output)
		}
	}
	if !diffOut.Contains(`"changed_paths"`) {
		t.Fatalf("workroom diff did not project: %s", diffOut.String())
	}
	controlState.mu.Lock()
	minted, teamSecret := controlState.mintedToken, controlState.teamSecret
	uploads := controlState.uploads
	controlState.mu.Unlock()
	if minted == "" {
		t.Fatal("mcp-proxy never minted a Recall token")
	}
	reply := mcpOut.String()
	if !strings.Contains(reply, `"result"`) {
		t.Fatalf("mcp-proxy reply = %q", reply)
	}
	if strings.Contains(reply, minted) || strings.Contains(reply, teamSecret) {
		t.Fatalf("mcp-proxy leaked a live secret: %q", reply)
	}
	if uploads == 0 {
		t.Fatalf("collector staged no uploads; collect output: %s %s", collectOut.String(), collectErrOut.String())
	}

	stopServe()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("resident serve: %v", err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("resident serve did not drain after cancellation")
	}
	select {
	case <-launchDone:
	case <-time.After(10 * time.Second):
		t.Fatal("launch did not return after serve shutdown")
	}

	if err := runtimeState.close(); err != nil {
		t.Fatalf("close resident runtime: %v", err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	defer reopened.Close()
	if err := reopened.AdoptEnrollmentScope(context.Background(), runtimeState.enrollment.Scope()); err != nil {
		t.Fatalf("adopt scope after reopen: %v", err)
	}
	receipt, err := reopened.WorktreeReleaseFor(context.Background(), identity.WorktreeID, testRunID)
	if err != nil {
		t.Fatalf("read durable release receipt: %v", err)
	}
	if receipt == nil {
		t.Fatal("no durable stop receipt was persisted before shutdown")
	}
	if receipt.Pid == 0 || receipt.OSMechanism == "" || receipt.ProvenAt.IsZero() {
		t.Fatalf("stop receipt is not proven: %+v", receipt)
	}
	if receipt.LaunchID == "" || receipt.ReceiptID == "" || receipt.ClaimID != e2eClaimID {
		t.Fatalf("stop receipt lost its writer fence: %+v", receipt)
	}
}

func e2eSealedBundle(t *testing.T) harnesssync.BundleRevision {
	t.Helper()
	revision := harnesssync.BundleRevision{
		ID:           e2eBundleRevisionID,
		Revision:     1,
		GitCommitOID: strings.Repeat("a", 40),
	}
	if err := harnesssync.SealBundle(&revision); err != nil {
		t.Fatalf("seal bundle: %v", err)
	}
	return revision
}

func e2eGitRepo(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, output)
		}
	}
	run("init", "--quiet")
	run("config", "user.email", "e2e@example.invalid")
	run("config", "user.name", "e2e")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("e2e\n"), 0o600); err != nil {
		t.Fatalf("write repo file: %v", err)
	}
	run("add", "README.md")
	run("commit", "--quiet", "-m", "initial")
	run("remote", "add", "origin", e2eOriginURL)
}

func e2eSeedClaudeTranscript(t *testing.T, roots, repo, secret string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(roots, "sessions"), 0o700); err != nil {
		t.Fatalf("mkdir transcript roots: %v", err)
	}
	lines := []string{
		fmt.Sprintf(`{"type":"user","uuid":"u1","sessionId":"e2e-native-session","cwd":%q,"gitBranch":"main","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":%q}}`, repo, "hello "+secret),
		fmt.Sprintf(`{"type":"assistant","uuid":"a1","sessionId":"e2e-native-session","cwd":%q,"gitBranch":"main","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":"done"}}`, repo),
	}
	if err := os.WriteFile(filepath.Join(roots, "sessions", "s1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
}

func e2eSleepCommand() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", "ping -n 60 127.0.0.1 >NUL"}
	}
	return []string{"sh", "-c", "sleep 60"}
}

func waitForResidentOutput(t *testing.T, out *lockedBuffer, fragment string, done <-chan error, errOut *lockedBuffer) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if out.Contains(fragment) {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("launch exited before %q: %v (stderr %s)", fragment, err, errOut.String())
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("launch never printed %q: stdout %s stderr %s", fragment, out.String(), errOut.String())
}
