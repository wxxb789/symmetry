package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestKnownHarnessAdapterUsesCanonicalHarnessKind(t *testing.T) {
	for _, binary := range []string{"claude", "claude-code", "claude_code", "claude.exe"} {
		adapter, known := knownHarnessAdapter(binary)
		if !known || adapter != string(harness.ClaudeCode) {
			t.Fatalf("%s adapter = %q, known=%v; want %q", binary, adapter, known, harness.ClaudeCode)
		}
	}
	if adapter, known := knownHarnessAdapter("codex"); !known || adapter != "codex" {
		t.Fatalf("codex adapter = %q, known=%v", adapter, known)
	}
	if _, known := knownHarnessAdapter("not-a-harness"); known {
		t.Fatal("an unknown binary must not be a known adapter")
	}
}

func TestCopilotDispatchIsAdapterOwned(t *testing.T) {
	adapter, known := knownHarnessAdapter("copilot")
	if !known || adapter != string(harness.Copilot) {
		t.Fatalf("copilot adapter = %q, known=%v", adapter, known)
	}

	resolved, got, trusted, err := resolveTrustedHarnessExecutable(filepath.Join("bin", "copilot"))
	if trusted {
		t.Fatalf("an explicit non-PATH copilot path must not be trusted: resolved=%q err=%v", resolved, err)
	}
	if got == nil || got.Kind() != harness.Copilot || resolved == "" {
		t.Fatalf("copilot dispatch identity = %q/%v", resolved, got)
	}
	if err == nil {
		t.Fatalf("copilot dispatch unexpectedly resolved a non-PATH binary: %q", resolved)
	}
}

// G-E2E (Goal 0047a/D7): Control refuses an unbound interactive writer admission
// with 422 binding_required. The daemon must surface that refusal before it opens
// a local worktree lock or starts any process for the waiter/argv.
func TestUnboundInteractiveWriterAdmissionRefusedBeforeDaemonLockOrProcess(t *testing.T) {
	const (
		workroomID   = "0193ad10-0000-7000-8000-0000000000e1"
		instanceID   = "0193ad10-0000-7000-8000-0000000000e2"
		instanceCred = "sym_inst_unbound_0047a_test_token_0001"
	)
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/workrooms/"+workroomID+"/admit" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "binding_required", "retry": "never"})
	}))
	defer controlSrv.Close()

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	repo := initWorkroomTestRepo(t)
	registerTestWriter(t, context.Background(), store, repo)
	client, err := control.New(controlSrv.URL)
	if err != nil {
		_ = store.Close()
		t.Fatalf("new control client: %v", err)
	}
	rt := &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: &state.Enrollment{InstanceID: instanceID, ControlURL: controlSrv.URL},
		token:      instanceCred,
		boundary:   egress.New(scrubber.NewRegistry()),
	}
	if err := rt.boundary.Register([]string{instanceCred}); err != nil {
		t.Fatalf("register credential: %v", err)
	}
	rt.refs.Store(1)
	defer func() { _ = rt.close() }()

	ctx := withRuntime(context.Background(), rt)
	err = runWorkroomAdmit(
		ctx,
		[]string{"--workroom", workroomID, "--path", repo, "--", "writer-must-not-start"},
		io.Discard,
	)
	if err == nil {
		t.Fatal("G-E2E: unbound interactive writer admission must fail visibly")
	}
	var protocolErr *control.ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr.Code != "binding_required" {
		t.Fatalf("G-E2E: admission error = %v, want binding_required ProtocolError", err)
	}
	locks, lockErr := store.WorktreeLocks(context.Background())
	if lockErr != nil {
		t.Fatalf("G-E2E: list worktree locks: %v", lockErr)
	}
	if len(locks) != 0 {
		t.Fatalf("G-E2E: unbound writer refusal created daemon local locks: %+v", locks)
	}
}

func TestWorkroomAdmitRejectsEmptyCommandBeforeAdmission(t *testing.T) {
	const (
		workroomID   = "0193ad10-0000-7000-8000-0000000000e9"
		instanceID   = "0193ad10-0000-7000-8000-0000000000ea"
		instanceCred = "sym_inst_no_argv_0048a_test_token_0001"
	)
	admitHits := 0
	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		admitHits++
		http.Error(w, "must not admit without a command", http.StatusInternalServerError)
	}))
	defer controlSrv.Close()

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	client, err := control.New(controlSrv.URL)
	if err != nil {
		_ = store.Close()
		t.Fatalf("new control client: %v", err)
	}
	rt := &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: &state.Enrollment{InstanceID: instanceID, ControlURL: controlSrv.URL},
		token:      instanceCred,
	}
	rt.refs.Store(1)
	defer func() { _ = rt.close() }()

	err = runWorkroomAdmit(withRuntime(context.Background(), rt), []string{"--workroom", workroomID}, io.Discard)
	if err == nil {
		t.Fatal("workroom admit without an agent command must fail before admission")
	}
	if admitHits != 0 {
		t.Fatalf("empty-argv admit made %d Control admission request(s)", admitHits)
	}
}
