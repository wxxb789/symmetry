package execution_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

const (
	workroomID   = "0193ad10-0000-7000-8000-0000000000a1"
	runID        = "0193ad10-0000-7000-8000-0000000000b1"
	requestID    = "0193ad10-0000-7000-8000-0000000000c1"
	taskID       = "0193ad10-0000-7000-8000-0000000000d1"
	transitionID = "end-transition-1"
)

// Route names of the Control calls the lifecycle makes.
const (
	admitCall    = "admit"
	terminalCall = "terminal"
	releaseCall  = "release"
	noLaunchCall = "no-launch"
	diffCall     = "diff"
)

// prelaunchID is the transition id of the terminal of a Run that never started.
func prelaunchID() string {
	sum := sha256.Sum256([]byte(runID))
	return "prelaunch-" + hex.EncodeToString(sum[:])[:32]
}

// fixture is one enrolled instance with a registered worktree, a real state
// store and outbox, and a contract-checked Control that accepts every call
// unless a test scripts otherwise. Every route validates its request schema.
type fixture struct {
	t        *testing.T
	store    *state.Store
	ctl      *controltest.Control
	engine   *execution.Engine
	box      *outbox.Outbox
	repo     gitrepo.Repo
	worktree worktreeid.Identity
	scope    string

	mu       sync.Mutex
	replies  map[string][]controltest.Reply
	observe  map[string]func(contractfake.Request)
	access   string
	runToken string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t: t, store: statetest.Open(t), ctl: controltest.New(t),
		replies: map[string][]controltest.Reply{}, observe: map[string]func(contractfake.Request){},
		access: "writer", runToken: "run-token-1",
	}
	f.scope = statetest.Enroll(t, f.store, f.ctl.URL()).Scope()
	// Only tests that run Git in the worktree need a checkout (see newCheckout).
	// The id is unique because evidence capture is guarded process-wide by it.
	dir := t.TempDir()
	digest := sha256.Sum256([]byte(dir))
	f.worktree = worktreeid.Identity{WorktreeID: hex.EncodeToString(digest[:]), Toplevel: dir}
	if err := f.store.RegisterWorktree(context.Background(), state.Worktree{
		WorktreeID: f.worktree.WorktreeID, Toplevel: f.worktree.Toplevel, GitDir: f.worktree.Toplevel,
		GitDirFSID: "git-dir", ToplevelFSID: "toplevel",
	}); err != nil {
		t.Fatal(err)
	}
	f.routes()
	f.wire()
	return f
}

// gitSlots limits the tests running Git at once.
var gitSlots = make(gitrepo.Limit, 2)

// newCheckout is newFixture over a real registered Git checkout.
func newCheckout(t *testing.T) *fixture {
	t.Helper()
	gitSlots.Acquire(t)
	f := newFixture(t)
	f.repo = gitrepo.New(t)
	f.worktree = statetest.RegisterWorktree(t, f.store, f.repo.Dir)
	return f
}

func (f *fixture) wire() {
	f.t.Helper()
	client, err := control.New(f.ctl.URL())
	if err != nil {
		f.t.Fatal(err)
	}
	f.engine = &execution.Engine{
		Store: f.store, Control: client, InstanceID: statetest.InstanceID, Token: statetest.InstanceToken,
		EnrollmentScope: f.scope, Scrub: func(b []byte) ([]byte, error) { return b, nil },
	}
	f.box = &outbox.Outbox{Store: f.store, Client: client, Token: statetest.InstanceToken, SettleSwitchStop: f.engine.SettleSwitchStop}
	f.engine.Receipts = f.box
}

// restart reopens the database as a new daemon process would.
func (f *fixture) restart() {
	f.t.Helper()
	path := f.store.Path()
	if err := f.store.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.store = statetest.OpenAt(f.t, path)
	if err := f.store.VerifyAndBindEnrollmentScope(context.Background(), f.scope); err != nil {
		f.t.Fatal(err)
	}
	f.wire()
}

// script queues replies for the next calls of a route; later calls succeed.
func (f *fixture) script(route string, replies ...controltest.Reply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[route] = append(f.replies[route], replies...)
}

// on runs check inside every call of route, before Control answers it.
func (f *fixture) on(route string, check func(contractfake.Request)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observe[route] = check
}

func (f *fixture) handle(method, path, schema, route string, accept func(contractfake.Request) controltest.Reply) {
	f.ctl.Handle(method, path, schema, func(request contractfake.Request) (int, []byte) {
		f.mu.Lock()
		check := f.observe[route]
		var reply *controltest.Reply
		if queued := f.replies[route]; len(queued) > 0 {
			reply, f.replies[route] = &queued[0], queued[1:]
		}
		f.mu.Unlock()
		if check != nil {
			check(request)
		}
		if reply == nil {
			accepted := accept(request)
			reply = &accepted
		}
		if reply.Drop {
			panic(http.ErrAbortHandler)
		}
		return reply.Status, reply.Body
	})
}

func (f *fixture) routes() {
	f.handle("POST", "/api/v2/workrooms/"+workroomID+"/admit", "workroom-admit-request", admitCall, f.admitted)
	for _, id := range []string{transitionID, prelaunchID()} {
		f.handle("PUT", "/api/v2/runs/"+runID+"/terminal/"+id, "terminal-transition", terminalCall, func(request contractfake.Request) controltest.Reply {
			var body struct{ State string }
			_ = json.Unmarshal(request.Body, &body)
			return controltest.JSON(200, map[string]any{"run_id": runID, "transition_id": id, "state": body.State, "replayed": false, "outcome": "accepted"})
		})
	}
	claims := "/api/v2/instances/" + statetest.InstanceID + "/worktree-claims/"
	released := func(contractfake.Request) controltest.Reply { return f.claimAck("unclaimed", "released") }
	f.handle("POST", claims+"release", "worktree-release", releaseCall, released)
	f.handle("POST", claims+"no-launch-stop", "no-launch-stop", noLaunchCall, released)
	f.handle("PUT", "/api/v2/tasks/"+taskID+"/diff", "diff-projection-request", diffCall, func(contractfake.Request) controltest.Reply {
		return controltest.JSON(200, map[string]any{"task_id": taskID, "diff": map[string]any{"head": strings.Repeat("a", 40), "dirty": true, "changed_paths": 1}})
	})
}

func (f *fixture) claimAck(claimState, outcome string) controltest.Reply {
	return controltest.JSON(200, map[string]any{
		"schema_version": "symmetry.v2.worktree_ack", "instance_id": statetest.InstanceID,
		"local_worktree_id": f.worktree.WorktreeID, "owner_run_id": nil, "state": claimState,
		"lock_version": 1, "outcome": outcome,
	})
}

func (f *fixture) admitted(request contractfake.Request) controltest.Reply {
	var body control.AdmitRequest
	_ = json.Unmarshal(request.Body, &body)
	f.mu.Lock()
	access, token := f.access, f.runToken
	f.mu.Unlock()
	return controltest.JSON(200, map[string]any{
		"kind": "workroom_turn", "run_id": runID, "execution_request_id": requestID, "workroom_id": workroomID,
		"task_id": taskID, "run_token": token, "claim_id": body.ClaimID, "local_worktree_id": body.LocalWorktreeID,
		"target_agent_profile": "codex", "access_mode": access, "epoch_id": 1, "redaction_version": 0,
		"seed_room_seq": 3, "observed_room_seq": 3, "seed_sha256": strings.Repeat("a", 64),
		"canonical_seed_json": "{}", "seed_payload": map[string]any{},
	})
}

func (f *fixture) request() control.AdmitRequest {
	return control.AdmitRequest{LocalWorktreeID: f.worktree.WorktreeID, RequestID: requestID, TargetAgentProfile: "codex"}
}

// admit returns a live Run that is closed with the test.
func (f *fixture) admit() *execution.Run {
	f.t.Helper()
	run, err := f.engine.Admit(context.Background(), workroomID, f.request())
	if err != nil {
		f.t.Fatalf("admit: %v", err)
	}
	f.t.Cleanup(func() {
		run.HandOffTerminal()
		_ = run.Close(context.Background(), nil, execution.Terminal{})
	})
	return run
}

// stop leaves run as Supervise does once its writer exited.
func (f *fixture) stop(run *execution.Run) {
	f.t.Helper()
	ctx := context.Background()
	if err := f.store.SetWriterLaunch(ctx, f.worktree.WorktreeID, run.RunID, run.ClaimID, true); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.RecordWriterStop(ctx, state.WorktreeRelease{
		WorktreeID: f.worktree.WorktreeID, OwnerRunID: run.RunID, ClaimID: run.ClaimID,
		OSMechanism: "windows_job_object", Pid: 4242,
	}); err != nil {
		f.t.Fatal(err)
	}
	execution.MarkStarted(run)
}

// stoppedWriter leaves what a writer leaves behind when the daemon dies after
// journaling its Stop Proof and before Control acknowledged the release.
func (f *fixture) stoppedWriter(change func(*state.WorktreeRelease)) state.WorktreeRelease {
	f.t.Helper()
	ctx := context.Background()
	journal := f.launchedWriter()
	release := state.WorktreeRelease{
		WorktreeID: f.worktree.WorktreeID, OwnerRunID: runID, ClaimID: journal.ClaimID,
		OSMechanism: "windows_job_object", Pid: 4242, TaskID: taskID, WorktreePath: f.worktree.Toplevel,
	}
	if change != nil {
		change(&release)
	}
	if err := f.store.RecordWriterStop(ctx, release); err != nil {
		f.t.Fatal(err)
	}
	return release
}

// launchedWriter leaves a writer whose launch barrier is up and has no stop.
func (f *fixture) launchedWriter() state.AdmissionJournal {
	f.t.Helper()
	journal := statetest.AdmitWriter(f.t, f.store, state.AdmissionJournal{WorktreeID: f.worktree.WorktreeID}, runID)
	if err := f.store.SetWriterLaunch(context.Background(), f.worktree.WorktreeID, runID, journal.ClaimID, true); err != nil {
		f.t.Fatal(err)
	}
	return journal
}

// route names the Control call a request made.
func route(request contractfake.Request) string {
	switch {
	case strings.HasSuffix(request.Path, "/admit"):
		return admitCall
	case strings.Contains(request.Path, "/terminal/"):
		return terminalCall
	case strings.HasSuffix(request.Path, "/release"):
		return releaseCall
	case strings.HasSuffix(request.Path, "/no-launch-stop"):
		return noLaunchCall
	case strings.HasSuffix(request.Path, "/diff"):
		return diffCall
	}
	return request.Path
}

// calls lists the Control calls made so far, in arrival order.
func (f *fixture) calls() []string {
	var routes []string
	for _, request := range f.ctl.Requests() {
		routes = append(routes, route(request))
	}
	return routes
}

func (f *fixture) requests(name string) []contractfake.Request {
	var out []contractfake.Request
	for _, request := range f.ctl.Requests() {
		if route(request) == name {
			out = append(out, request)
		}
	}
	return out
}

// lock returns the Writer Lock of the checkout, or nil when it is free.
func (f *fixture) lock() *state.WorktreeLock {
	f.t.Helper()
	lock, found, err := f.store.WorktreeLockFor(context.Background(), f.worktree.WorktreeID)
	if err != nil {
		f.t.Fatal(err)
	}
	if !found {
		return nil
	}
	return lock
}

func (f *fixture) release() *state.WorktreeRelease {
	f.t.Helper()
	release, err := f.store.WorktreeReleaseFor(context.Background(), f.worktree.WorktreeID, runID)
	if err != nil {
		f.t.Fatal(err)
	}
	return release
}

func (f *fixture) pendingAdmissions() []state.AdmissionJournal {
	f.t.Helper()
	pending, err := f.store.PendingAdmissions(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return pending
}

func child(t *testing.T, script childproc.Script) execution.Process {
	t.Helper()
	argv := childproc.Argv(t, script)
	// A race-instrumented child otherwise sleeps a second before exiting.
	env := append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	return execution.Process{Plan: supervise.Plan{Command: supervise.Command{Path: argv[0], Args: argv[1:], Env: env}}}
}
