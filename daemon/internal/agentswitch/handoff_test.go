package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type fakeStore struct {
	mu       sync.Mutex
	lock     string
	released int
	attempts map[string]state.SwitchSeedAttempt
}

func newFakeStore() *fakeStore {
	return &fakeStore{attempts: map[string]state.SwitchSeedAttempt{}}
}

func (s *fakeStore) ClaimLocalWorktreeLock(_ context.Context, _, _, _, switchID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != "" && s.lock != switchID {
		return false, nil
	}
	s.lock = switchID
	return true, nil
}

func (s *fakeStore) ReleaseLocalWorktreeLock(_ context.Context, _, switchID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == switchID {
		s.lock = ""
		s.released++
	}
	return nil
}

func (s *fakeStore) RecordSwitchSeedAttempt(_ context.Context, attempt state.SwitchSeedAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts[attempt.SwitchID] = attempt
	return nil
}

type fakeConverter struct {
	available  bool
	conversion Conversion
	err        error
	called     bool
	argsDir    string
}

func (c *fakeConverter) Available(string) bool { return c.available }

func (c *fakeConverter) Continue(_ context.Context, dir string, _ Source, _, _ string) (Conversion, error) {
	c.called = true
	c.argsDir = dir
	return c.conversion, c.err
}

var testSwitchID = "0193ad20-0000-7000-8000-000000000001"
var testWorktreeID = "0193ac01-0000-7000-8000-000000000002"

const testClaimID = "0193ad20-0000-7000-8000-000000000006"

var testRunID = "0193ad09-0000-7000-8000-000000000003"

func baseRequest(t *testing.T) Request {
	t.Helper()
	worktree := t.TempDir()
	return Request{
		SwitchID:     testSwitchID,
		WorktreeID:   testWorktreeID,
		WorktreePath: worktree,
		StagingRoot:  filepath.Join(t.TempDir(), "switch-staging"),
		TargetKind:   "codex",
		FromRunID:    testRunID,
		ClaimID:      testClaimID,
		Source:       Source{Provider: "claude_code", ID: "session-1"},
		Context: ContextInputs{
			Attribution: "You are a supervised Symmetry agent.",
			Contract:    "Keep the worktree dirty.",
			Plan:        []string{"- [pending] finish the patch"},
			DiffSummary: "modified control/lib/example.ex",
			RoomTurns:   []string{"<room-turn seq=\"1\">hello</room-turn>"},
			TargetKind:  "codex",
		},
	}
}

func successDeps(t *testing.T, converter *fakeConverter) Deps {
	t.Helper()
	return Deps{
		Store: newFakeStore(),
		Stop: func(context.Context) (StopProof, error) {
			return StopProof{RunId: testRunID, ClaimId: testClaimID, WaitStopped: true, OsMechanism: "windows_job_object"}, nil
		},
		Converter:   converter,
		GitStatus:   func(context.Context, string) (GitSnapshot, error) { return GitSnapshot{HEAD: "abc", Dirty: 2}, nil },
		StagingRoot: "",
	}
}

func TestMarkerBindsSwitchAndRejectsTampering(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteMarker(dir, Marker{SwitchID: testSwitchID, SeededTargetSession: "target-session"})
	if err != nil {
		t.Fatalf("write marker: %v", err)
	}

	marker, err := ReadMarker(dir, testSwitchID)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if marker.SeededTargetSession != "target-session" || marker.SHA256 != MarkerDigest(testSwitchID, "target-session") {
		t.Fatalf("marker = %+v", marker)
	}

	if _, err := ReadMarker(dir, "0193ad20-0000-7000-8000-000000000099"); !errors.Is(err, ErrForeignMarker) {
		t.Fatalf("foreign switch err = %v", err)
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read marker file: %v", err)
	}
	tampered := strings.Replace(string(encoded), "target-session", "other-session", 1)
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatalf("write tampered marker: %v", err)
	}
	if _, err := ReadMarker(dir, testSwitchID); err == nil {
		t.Fatal("tampered marker was accepted")
	}
}

func TestReconcileNeverAdoptsAnotherSwitch(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	if _, err := WriteMarker(first, Marker{SwitchID: testSwitchID, SeededTargetSession: "one"}); err != nil {
		t.Fatalf("write first: %v", err)
	}
	if _, err := WriteMarker(second, Marker{SwitchID: "0193ad20-0000-7000-8000-000000000099", SeededTargetSession: "two"}); err != nil {
		t.Fatalf("write second: %v", err)
	}

	if _, err := Reconcile(first, testSwitchID); err != nil {
		t.Fatalf("reconcile first: %v", err)
	}
	if _, err := Reconcile(second, testSwitchID); !errors.Is(err, ErrForeignMarker) {
		t.Fatalf("foreign reconcile err = %v", err)
	}
	if _, err := Reconcile(t.TempDir(), testSwitchID); !errors.Is(err, ErrNoMarker) {
		t.Fatalf("missing reconcile err = %v", err)
	}
}

func TestConstructedSeedIsDeterministicAndBounded(t *testing.T) {
	inputs := ContextInputs{
		Attribution: "attr",
		Contract:    strings.Repeat("contract ", 2_000),
		Plan:        []string{"- [pending] step"},
		DiffSummary: "diff",
		RoomTurns:   []string{"turn"},
		TargetKind:  "pi",
	}

	first := BuildSeed(inputs)
	second := BuildSeed(inputs)
	if first != second {
		t.Fatal("constructed seed is not deterministic")
	}
	if len(first) > seedCap {
		t.Fatalf("seed bytes = %d, cap = %d", len(first), seedCap)
	}
	if !strings.Contains(first, "[truncated]") {
		t.Fatal("oversized contract was not truncated")
	}

	dir := t.TempDir()
	bundle, err := WriteSeed(dir, testSwitchID, inputs)
	if err != nil {
		t.Fatalf("write seed: %v", err)
	}
	if _, err := os.Stat(bundle.Path); err != nil {
		t.Fatalf("seed path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "seed-manifest.json")); err != nil {
		t.Fatalf("manifest: %v", err)
	}
}

type fakeRunner struct {
	lookPathErr error
	output      []byte
	runErr      error
	args        []string
	dir         string
}

func (r *fakeRunner) LookPath(string) (string, error) {
	if r.lookPathErr != nil {
		return "", r.lookPathErr
	}
	return "ccc", nil
}

func (r *fakeRunner) Run(_ context.Context, dir, _ string, args []string) ([]byte, error) {
	r.dir = dir
	r.args = args
	return r.output, r.runErr
}

func TestCCCInvocationAndContractParsing(t *testing.T) {
	runner := &fakeRunner{output: []byte(`{"converted":true,"installed":true,"loaded":true,"seeded_target_session_id":"target","losses":{"encrypted_thinking_stripped":1,"role_flattened":2,"aborted_partial_tool":0,"truncated_tool_output":3,"fallback_constructed_context":0}}`)}
	client := &Client{Runner: runner, Binary: "ccc", Timeout: time.Second}

	conversion, err := client.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "session-1"}, "codex", "/staging")
	if err != nil {
		t.Fatalf("continue: %v", err)
	}
	if !conversion.Converted || !conversion.Installed || !conversion.Loaded || conversion.SeededTargetSession != "target" {
		t.Fatalf("conversion = %+v", conversion)
	}
	if conversion.Losses.RoleFlattened != 2 || conversion.Losses.TruncatedToolOutput != 3 {
		t.Fatalf("losses = %+v", conversion.Losses)
	}

	want := []string{"continue", "claude:session-1", "--to", "codex", "--target-home", "/staging", "--verify", "load", "--json"}
	if strings.Join(runner.args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args = %v", runner.args)
	}
}

func TestCCCMissingBinaryAndInvalidJSON(t *testing.T) {
	missing := &Client{Runner: &fakeRunner{lookPathErr: errors.New("not found")}, Binary: "ccc"}
	if _, err := missing.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "s"}, "codex", "/staging"); !errors.Is(err, ErrCCCMissing) {
		t.Fatalf("missing binary err = %v", err)
	}

	invalid := &Client{Runner: &fakeRunner{output: []byte(`{"converted":true}`)}, Binary: "ccc"}
	if _, err := invalid.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "s"}, "codex", "/staging"); err == nil {
		t.Fatal("incomplete ccc json was accepted")
	}

	unsupported := &Client{Runner: &fakeRunner{}, Binary: "ccc"}
	if _, err := unsupported.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "s"}, "omo", "/staging"); err == nil {
		t.Fatal("unsupported target was accepted")
	}
}

func TestExecuteConvertsAndInstallsMarker(t *testing.T) {
	request := baseRequest(t)
	converter := &fakeConverter{
		available: true,
		conversion: Conversion{
			Converted:           true,
			Installed:           true,
			Loaded:              true,
			SeededTargetSession: "target-session",
			Losses:              Losses{EncryptedThinkingStripped: 1, RoleFlattened: 1},
		},
	}
	deps := successDeps(t, converter)
	deps.StagingRoot = request.StagingRoot

	result, err := Execute(context.Background(), deps, request)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.RolledBack || result.Blocked {
		t.Fatalf("result = %+v", result)
	}
	if !result.Fidelity.Converted || !result.Fidelity.Installed || !result.Fidelity.Loaded {
		t.Fatalf("fidelity = %+v", result.Fidelity)
	}
	if !converter.called || converter.argsDir != request.WorktreePath {
		t.Fatalf("converter called=%v dir=%s", converter.called, converter.argsDir)
	}

	marker, err := Reconcile(filepath.Join(request.StagingRoot, request.SwitchID), request.SwitchID)
	if err != nil {
		t.Fatalf("marker reconcile: %v", err)
	}
	if marker.SeededTargetSession != "target-session" {
		t.Fatalf("marker = %+v", marker)
	}
}

func TestExecuteStopFailureKeepsFenceAndNeverSeeds(t *testing.T) {
	request := baseRequest(t)
	converter := &fakeConverter{available: true}
	deps := successDeps(t, converter)
	deps.StagingRoot = request.StagingRoot
	deps.Stop = func(context.Context) (StopProof, error) {
		return StopProof{}, errors.New("descendants still alive")
	}

	result, err := Execute(context.Background(), deps, request)
	if !errors.Is(err, ErrStopUnproven) {
		t.Fatalf("err = %v", err)
	}
	if !result.Blocked || result.RolledBack {
		t.Fatalf("result = %+v", result)
	}
	if converter.called {
		t.Fatal("converter ran without a stop proof")
	}
	store := deps.Store.(*fakeStore)
	if store.lock != request.SwitchID {
		t.Fatalf("fence was released: %q", store.lock)
	}
}

func TestExecuteConversionFailureRollsBackStaging(t *testing.T) {
	request := baseRequest(t)
	converter := &fakeConverter{available: true, err: errors.New("ccc failed")}
	deps := successDeps(t, converter)
	deps.StagingRoot = request.StagingRoot

	result, err := Execute(context.Background(), deps, request)
	if err == nil {
		t.Fatal("expected conversion failure")
	}
	if !result.RolledBack {
		t.Fatalf("result = %+v", result)
	}
	if _, statErr := os.Stat(filepath.Join(request.StagingRoot, request.SwitchID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staging dir remains: %v", statErr)
	}
	if store := deps.Store.(*fakeStore); store.lock != "" {
		t.Fatalf("lock not released: %q", store.lock)
	}
}

func TestExecuteFallsBackToConstructedContext(t *testing.T) {
	request := baseRequest(t)
	deps := successDeps(t, nil)
	deps.Converter = nil
	deps.StagingRoot = request.StagingRoot

	result, err := Execute(context.Background(), deps, request)
	if err != nil {
		t.Fatalf("execute fallback: %v", err)
	}
	if result.Fidelity.Converted || result.Fidelity.Installed || result.Fidelity.Loaded {
		t.Fatalf("fallback claimed conversion: %+v", result.Fidelity)
	}
	if result.Fidelity.Losses.FallbackConstructed != 1 {
		t.Fatalf("losses = %+v", result.Fidelity.Losses)
	}
	if _, err := os.Stat(result.SeedPath); err != nil {
		t.Fatalf("seed path: %v", err)
	}
	if _, err := Reconcile(filepath.Join(request.StagingRoot, request.SwitchID), request.SwitchID); err == nil {
		t.Fatal("fallback wrote an installation marker")
	}
}

func TestExecuteRejectsContradictingLocalOwner(t *testing.T) {
	request := baseRequest(t)
	store := newFakeStore()
	store.lock = "0193ad20-0000-7000-8000-000000000099"
	deps := successDeps(t, &fakeConverter{available: true})
	deps.Store = store
	deps.StagingRoot = request.StagingRoot

	if _, err := Execute(context.Background(), deps, request); !errors.Is(err, ErrWorktreeBusy) {
		t.Fatalf("err = %v", err)
	}
}

func TestCompletionBodyHonorsNullSeededSessionForAbort(t *testing.T) {
	result := Result{
		StopProof: StopProof{RunId: testRunID, ClaimId: testClaimID, WaitStopped: true, OsMechanism: "linux_process_group"},
		Fidelity: Fidelity{
			Converted: false,
			Installed: false,
			Loaded:    false,
			Losses:    Losses{FallbackConstructed: 1},
		},
	}

	body, err := BuildCompletionBody(testSwitchID, result, "aborted", errors.New("ccc failed"))
	if err != nil {
		t.Fatalf("build body: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	fidelity := decoded["fidelity"].(map[string]any)
	if fidelity["seeded_target_session_id"] != nil {
		t.Fatalf("aborted seeded session = %v", fidelity["seeded_target_session_id"])
	}
	if decoded["error"] != "ccc failed" {
		t.Fatalf("error = %v", decoded["error"])
	}
}
