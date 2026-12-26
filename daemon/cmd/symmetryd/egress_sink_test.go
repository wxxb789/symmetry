package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

const (
	testInstanceID  = "0193ac10-1234-7abc-8def-0123456789ab"
	testWorktreeID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testRunID       = "0193ac10-5678-7abc-8def-0123456789ab"
	credentialShape = "sk-ant-canary-0123456789abcdef"
)

// sinkRecorder captures the exact bytes the daemon posts to Control.
type sinkRecorder struct {
	bodies   [][]byte
	paths    []string
	statuses map[string]int
	ack      map[string]any
}

func (s *sinkRecorder) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.bodies = append(s.bodies, body)
		s.paths = append(s.paths, r.URL.Path)
		if s.statuses != nil {
			if status, ok := s.statuses[r.URL.Path]; ok && status >= 400 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"rejected"}`))
				return
			}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(s.ack)
	})
}

func (s *sinkRecorder) joined() string {
	parts := make([]string, 0, len(s.bodies))
	for _, body := range s.bodies {
		parts = append(parts, string(body))
	}
	return strings.Join(parts, "\n")
}

func newTestRuntime(t *testing.T, server *httptest.Server, token string) *daemonRuntime {
	t.Helper()
	return newTestRuntimeWithHTTPClient(t, server.URL, token, nil)
}

func newTestRuntimeWithHTTPClient(t *testing.T, baseURL, token string, httpClient *http.Client) *daemonRuntime {
	t.Helper()
	client, err := control.NewWithHTTPClient(baseURL, httpClient)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}
	store, err := state.Open(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		t.Fatal("egress boundary is required")
	}
	if err := boundary.Register([]string{token}); err != nil {
		t.Fatalf("register token: %v", err)
	}
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		if scrubbed, _, err := boundary.Envelope(raw); err == nil {
			return scrubbed, nil
		}
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})

	return &daemonRuntime{
		client: client,
		store:  store,
		enrollment: &state.Enrollment{
			InstanceID:   testInstanceID,
			ControlURL:   baseURL,
			InstanceKind: "member",
		},
		token:    token,
		boundary: boundary,
	}
}

func worktreeAck() map[string]any {
	return map[string]any{
		"schema_version":    "symmetry.v2.worktree_ack",
		"instance_id":       testInstanceID,
		"worktree_id":       "0193ac10-9999-7abc-8def-0123456789ab",
		"local_worktree_id": testWorktreeID,
		"owner_run_id":      testRunID,
		"owner_session_id":  "session-1",
		"state":             "writer",
		"lock_version":      2,
		"outcome":           "retained",
	}
}

// The real HTTP sink must never carry a credential-shaped value, and the ACK it
// receives must satisfy the shared worktree-ack schema including schema_version.
func TestRegistrationSinkIsScrubbedAndAckIsVersioned(t *testing.T) {
	recorder := &sinkRecorder{ack: worktreeAck()}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, credentialShape)
	summary := readOnlySummary{Branch: "feature/" + credentialShape, Head: "", Dirty: true, ChangedPaths: 1}
	identity := worktreeid.Identity{
		WorktreeID:    testWorktreeID,
		GitDirFSID:    "dev:1/ino:2",
		ToplevelFSID:  "dev:1/ino:3",
		CommonDirFSID: "dev:1/ino:4",
		Toplevel:      "/repo/worktree",
		GitDir:        "/repo/worktree/.git",
	}

	if _, err := registerWorktree(context.Background(), runtime, identity, summary); err != nil {
		t.Fatalf("register: %v", err)
	}

	if got := recorder.joined(); strings.Contains(got, credentialShape) {
		t.Fatalf("registration body leaked the credential-shaped token: %s", got)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.bodies[0], &body); err != nil {
		t.Fatalf("decode registration body: %v", err)
	}
	if body["git_common_dir_fs_id"] != "dev:1/ino:4" {
		t.Fatalf("registration must send the common-dir identity, got %v", body["git_common_dir_fs_id"])
	}
	// The client only returns after the shared schema accepted the ACK.
	if recorder.paths[0] != "/api/v2/instances/"+testInstanceID+"/worktrees/"+testWorktreeID {
		t.Fatalf("unexpected sink path %q", recorder.paths[0])
	}
}

// A registration ACK without schema_version is exactly the envelope the Go
// client used to reject; the client must keep rejecting it.
func TestRegistrationRejectsUnversionedAck(t *testing.T) {
	ack := worktreeAck()
	delete(ack, "schema_version")

	recorder := &sinkRecorder{ack: ack}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, "sym_instance_token_1234567890")
	identity := worktreeid.Identity{
		WorktreeID:    testWorktreeID,
		GitDirFSID:    "dev:1/ino:2",
		ToplevelFSID:  "dev:1/ino:3",
		CommonDirFSID: "dev:1/ino:4",
		Toplevel:      "/repo/worktree",
		GitDir:        "/repo/worktree/.git",
	}

	if _, err := registerWorktree(context.Background(), runtime, identity, readOnlySummary{}); err == nil {
		t.Fatal("an ACK without schema_version was accepted")
	}
}

func TestReleaseRefusesWithoutDurableStopReceipt(t *testing.T) {
	recorder := &sinkRecorder{ack: worktreeAck()}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	if err := runtime.store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID: testWorktreeID, OwnerRunID: testRunID, OwnerSessionID: "session-1",
	}); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	_, err := releaseWriter(ctx, runtime, testWorktreeID, testRunID, "session-1")
	if !errors.Is(err, state.ErrWorktreeReleaseNotProven) {
		t.Fatalf("release without a receipt = %v, want ErrWorktreeReleaseNotProven", err)
	}
	if len(recorder.bodies) != 0 {
		t.Fatalf("release without proof sent %d request(s)", len(recorder.bodies))
	}
	if _, found, _ := runtime.store.WorktreeLockFor(ctx, testWorktreeID); !found {
		t.Fatal("release without proof cleared the local claim")
	}
}

func TestReleaseKeepsLocalClaimUntilControlAcknowledges(t *testing.T) {
	ack := worktreeAck()
	ack["state"] = "unclaimed"
	ack["owner_run_id"] = nil
	ack["owner_session_id"] = nil
	ack["outcome"] = "released"

	recorder := &sinkRecorder{ack: ack, statuses: map[string]int{
		"/api/v2/instances/" + testInstanceID + "/worktree-claims/release": http.StatusInternalServerError,
	}}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	if err := runtime.store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID: testWorktreeID, OwnerRunID: testRunID, OwnerSessionID: "session-1",
		LaunchID: "launch-1", ClaimID: testInstanceID, Generation: 1, RuntimeEpoch: 0,
	}); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := runtime.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID: testWorktreeID, OwnerRunID: testRunID, OwnerSessionID: "session-1",
		LaunchID: "launch-1", ReceiptID: "rcpt-1", ClaimID: testInstanceID, Generation: 1, RuntimeEpoch: 0,
		OSMechanism: "windows_job_object", Pid: 4242,
	}); err != nil {
		t.Fatalf("record release: %v", err)
	}

	if _, err := releaseWriter(ctx, runtime, testWorktreeID, testRunID, "session-1"); err == nil {
		t.Fatal("release reported success without a Control acknowledgement")
	}
	if _, found, _ := runtime.store.WorktreeLockFor(ctx, testWorktreeID); !found {
		t.Fatal("a failed release deleted the local claim before Control acknowledged it")
	}
	pending, err := runtime.store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("lost replayable receipt: %+v err=%v", pending, err)
	}

	recorder.statuses = nil
	if _, err := releaseWriter(ctx, runtime, testWorktreeID, testRunID, "session-1"); err != nil {
		t.Fatalf("replay release: %v", err)
	}
	if len(recorder.bodies) != 2 {
		t.Fatalf("replay sent %d requests, want 2", len(recorder.bodies))
	}
	if _, found, _ := runtime.store.WorktreeLockFor(ctx, testWorktreeID); found {
		t.Fatal("acknowledged release kept the local claim")
	}
	if pending, err = runtime.store.PendingWorktreeReleases(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending after acknowledgement = %+v err=%v", pending, err)
	}
	if strings.Contains(recorder.joined(), credentialShape) {
		t.Fatal("release body leaked a credential-shaped value")
	}
}

// The SQLite outbox is a real content-bearing sink: only scrubbed bytes may be
// persisted, and a runtime without a boundary may not persist at all.
func TestOutboxSinkPersistsOnlyScrubbedBytes(t *testing.T) {
	store, err := state.Open(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register([]string{credentialShape}); err != nil {
		t.Fatalf("register: %v", err)
	}
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		if scrubbed, _, err := boundary.Envelope(raw); err == nil {
			return scrubbed, nil
		}
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})
	runtime := &daemonRuntime{store: store, boundary: boundary}
	ctx := context.Background()

	payload := []byte(`{"tool":"bash","stdout":"` + credentialShape + `"}`)
	if err := runtime.journalOutbox(ctx, "effect-canary", "terminal_transition", payload); err != nil {
		t.Fatalf("journal outbox: %v", err)
	}
	pending, err := store.PendingOutbox(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending outbox = %+v err=%v", pending, err)
	}
	if strings.Contains(string(pending[0].Payload), credentialShape) {
		t.Fatalf("SQLite outbox leaked the credential: %s", pending[0].Payload)
	}

	unbounded := &daemonRuntime{store: store}
	if err := unbounded.journalOutbox(ctx, "effect-unbounded", "terminal_transition", payload); !errors.Is(err, egress.ErrUnavailable) {
		t.Fatalf("journal without a boundary = %v, want ErrUnavailable", err)
	}
	pending, err = store.PendingOutbox(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("a boundary-less runtime persisted a row: %+v err=%v", pending, err)
	}
}

// The daemon and Control must compute the identical reviewed-preview digest, or
// every consent would be rejected as a stale preview.
func TestProposalPreviewDigestMatchesSharedFixtures(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "contracts", "fixtures", "preview", "cases.json"))
	if err != nil {
		t.Fatalf("read shared preview fixtures: %v", err)
	}
	var corpus struct {
		Cases []struct {
			Name   string            `json:"name"`
			Fields map[string]string `json:"fields"`
			Digest string            `json:"preview_sha256"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parse shared preview fixtures: %v", err)
	}
	if len(corpus.Cases) < 2 {
		t.Fatalf("shared preview corpus is too small: %d", len(corpus.Cases))
	}

	for _, testCase := range corpus.Cases {
		fields := testCase.Fields
		got := previewSHA256([]string{
			fields["artifact_id"],
			fields["target_path"],
			fields["content_sha256"],
			fields["base_content_sha256"],
			fields["unified_diff"],
			fields["managed_patch"],
		})
		if got != testCase.Digest {
			t.Fatalf("%s: preview digest = %s, want %s", testCase.Name, got, testCase.Digest)
		}
	}
}

// A valid >16 KiB HTTP envelope (e.g. a large heartbeat or merge proposal)
// MUST remain a valid JSON object after scrubbing while redacting secrets.
func TestLargeHTTPEnvelopePreservesObjectSchemaAndRedactsCanary(t *testing.T) {
	recorder := &sinkRecorder{ack: map[string]any{
		"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
		"instance_id":          testInstanceID,
		"accepted_at":          "2026-12-09T10:00:00.123456789Z",
		"registered_worktrees": 0,
		"bundle":               nil,
	}}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, credentialShape)
	largeEntries := make([]map[string]any, 0, 120)
	for i := range 120 {
		largeEntries = append(largeEntries, map[string]any{
			"artifact_id":        "skill-large",
			"kind":               "skill",
			"scope":              "team",
			"target_path":        "~/.agents/skills/team--large",
			"bundle_revision_id": testInstanceID,
			"content_sha256":     testWorktreeID,
			"received_at":        "2026-12-09T10:00:00.123456789Z",
			"summary":            strings.Repeat("x", 160) + " #" + string(rune('a'+i%26)) + " " + credentialShape,
		})
	}
	raw, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.worktree_heartbeat",
		"instance_id":    testInstanceID,
		"generated_at":   "2026-12-09T10:00:00.123456789Z",
		"worktrees":      []any{},
		"harnesses":      []any{},
		"harness": map[string]any{
			"drift":                   map[string]any{"missing": []any{}, "modified": []any{}, "untracked": []any{}, "pending_approval": []any{}, "merge_required": []any{}},
			"pending_merge_proposals": 0,
			"provenance":              largeEntries,
		},
	})
	if err != nil {
		t.Fatalf("marshal large envelope: %v", err)
	}
	if len(raw) <= scrubber.MaxStructuredFieldBytes {
		t.Fatalf("test envelope must exceed 16 KiB, got %d bytes", len(raw))
	}
	scrubbed, err := runtime.scrubStructured(raw)
	if err != nil {
		t.Fatalf("scrubStructured large envelope: %v", err)
	}
	if strings.Contains(string(scrubbed), credentialShape) {
		t.Fatalf("large envelope leaked canary")
	}
	var decoded map[string]any
	if err := json.Unmarshal(scrubbed, &decoded); err != nil {
		t.Fatalf("scrubbed large envelope is no longer a JSON object: %v (%s)", err, string(scrubbed[:min(80, len(scrubbed))]))
	}
	if decoded["schema_version"] != "symmetry.v2.worktree_heartbeat" {
		t.Fatalf("schema_version lost: %v", decoded["schema_version"])
	}
	// Post the scrubbed >16 KiB heartbeat to Control client to prove wire validity.
	if _, err := runtime.client.Heartbeat(context.Background(), runtime.token, runtime.instanceID(), scrubbed); err != nil {
		t.Fatalf("client.Heartbeat rejected large scrubbed envelope: %v", err)
	}
	if strings.Contains(recorder.joined(), credentialShape) {
		t.Fatalf("posted large heartbeat leaked canary")
	}
}

// Envelope scrubbing MUST preserve structural sensitive-key redaction, numeric
// exact-credential redaction, strict UTF-8 / duplicate-key rejection, and per-field
// 16 KiB withholding.
func TestEnvelopePreservesStrictScrubberSemantics(t *testing.T) {
	reg := scrubber.NewRegistry()
	if err := reg.Replace([]string{"98765432109876543210"}); err != nil {
		t.Fatalf("register numeric secret: %v", err)
	}
	boundary := egress.New(reg)

	// 1. Sensitive key opaque value + numeric exact credential + >16 KiB member.
	oversized := strings.Repeat("z", scrubber.MaxStructuredFieldBytes+10)
	raw := []byte(`{"nested":{"password":"opaque-not-a-prefix","pin":98765432109876543210},"big":"` + oversized + `","ok":"safe"}`)
	scrubbed, stats, err := boundary.Envelope(raw)
	if err != nil {
		t.Fatalf("Envelope failed on valid strict JSON: %v", err)
	}
	if strings.Contains(string(scrubbed), "opaque-not-a-prefix") {
		t.Fatalf("sensitive key password was not redacted: %s", scrubbed)
	}
	if strings.Contains(string(scrubbed), "98765432109876543210") {
		t.Fatalf("numeric exact credential was not redacted: %s", scrubbed)
	}
	if strings.Contains(string(scrubbed), oversized) {
		t.Fatalf("oversized field was not withheld: %s", scrubbed)
	}
	if stats.OmittedFields == 0 || stats.RedactedCount < 2 {
		t.Fatalf("unexpected scrub stats: %+v", stats)
	}

	// 2. Duplicate keys and invalid UTF-8 MUST be rejected by Envelope.
	if _, _, err := boundary.Envelope([]byte(`{"a":1,"a":2}`)); err == nil {
		t.Fatal("Envelope accepted duplicate JSON keys")
	}
	// Duplicate key nested inside an omitted subtree (oversized key >16 KiB)
	// MUST still fail strict envelope validation.
	oversizedKey := strings.Repeat("k", scrubber.MaxStructuredFieldBytes+10)
	if _, _, err := boundary.Envelope([]byte(`{"` + oversizedKey + `":{"nested":{"dup":1,"dup":2}},"ok":"safe"}`)); err == nil {
		t.Fatal("Envelope accepted duplicate JSON keys inside an omitted subtree")
	}
	if _, _, err := boundary.Envelope([]byte("{\"a\":\"\xff\"}")); err == nil {
		t.Fatal("Envelope accepted invalid UTF-8")
	}
}

// Even calling Store.EnqueueOutbox directly on a production-configured store
// enforces the scrubbing boundary structurally before SQLite persistence.
func TestStoreEnqueueOutboxStructurallyScrubsWhenBound(t *testing.T) {
	recorder := &sinkRecorder{ack: worktreeAck()}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, credentialShape)
	ctx := context.Background()

	if err := runtime.store.EnqueueOutbox(ctx, "direct-call-canary", "terminal_transition", []byte(`{"stdout":"`+credentialShape+`"}`)); err != nil {
		t.Fatalf("direct EnqueueOutbox: %v", err)
	}
	pending, err := runtime.store.PendingOutbox(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v err=%v", pending, err)
	}
	if strings.Contains(string(pending[0].Payload), credentialShape) {
		t.Fatalf("direct Store.EnqueueOutbox leaked canary: %s", pending[0].Payload)
	}
}

// An unavailable or replaced unreported checkout must be isolated instead of
// aborting heartbeat reporting for healthy worktrees.
func TestHeartbeatIsolatesReplacedUnreportedCheckout(t *testing.T) {
	recorder := &sinkRecorder{ack: worktreeAck()}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	// Healthy already-reported worktree.
	if err := runtime.store.RegisterWorktree(ctx, state.Worktree{
		WorktreeID: testWorktreeID, GitDirFSID: "dev:1/ino:1", ToplevelFSID: "dev:1/ino:2",
		Toplevel: "/healthy", GitDir: "/healthy/.git", ReportedAt: utcNow(),
	}); err != nil {
		t.Fatalf("register healthy: %v", err)
	}
	// Unreported worktree whose registration fails (server returns 500 for it).
	badID := strings.Repeat("b", 64)
	recorder.statuses = map[string]int{
		"/api/v2/instances/" + testInstanceID + "/worktrees/" + badID: http.StatusInternalServerError,
	}
	if err := runtime.store.RegisterWorktree(ctx, state.Worktree{
		WorktreeID: badID, GitDirFSID: "dev:2/ino:1", ToplevelFSID: "dev:2/ino:2",
		Toplevel: "/missing-checkout", GitDir: "/missing-checkout/.git",
	}); err != nil {
		t.Fatalf("register bad: %v", err)
	}

	body, reportedIDs, err := buildHeartbeat(ctx, runtime)
	if err != nil {
		t.Fatalf("buildHeartbeat aborted on single bad checkout: %v", err)
	}
	if len(reportedIDs) != 1 || reportedIDs[0] != testWorktreeID {
		t.Fatalf("expected healthy worktree only, got %v", reportedIDs)
	}
	if !strings.Contains(string(body), testWorktreeID) || strings.Contains(string(body), badID) {
		t.Fatalf("heartbeat body did not isolate bad checkout: %s", string(body))
	}
}

// P1-2: Lost Control ACK during `admitting` must be recoverable on exact retry
// with the same persisted launch_id, while concurrent `starting`/`started`
// launches remain strictly rejected by atomic CAS.
func TestClaimLostACKAdmittingRecoversWhileStartingRejectsSecondLaunch(t *testing.T) {
	ack := worktreeAck()
	ack["state"] = "writer"
	ack["owner_run_id"] = testRunID
	ack["owner_session_id"] = "session-1"
	ack["outcome"] = "updated"

	claimPath := "/api/v2/instances/" + testInstanceID + "/worktree-claims"
	recorder := &sinkRecorder{
		ack:      ack,
		statuses: map[string]int{claimPath: http.StatusBadGateway},
	}
	server := httptest.NewServer(recorder.handler())
	defer server.Close()

	runtime := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	opts := claimWriterOptions{
		LaunchID:           "launch-first",
		ClaimID:            testInstanceID,
		Generation:         1,
		RuntimeEpoch:       2,
		HasEpoch:           true,
		ReconcileAdmitting: true,
	}

	// First attempt: Control returns 502 (lost ACK / ambiguous). Local row MUST
	// stay durable in `admitting` with launch-first (no child started).
	if _, err := claimWriterWithOptions(ctx, runtime, testWorktreeID, testRunID, "session-1", opts); err == nil {
		t.Fatal("expected 502 failure on lost Control ACK")
	}
	lock, found, err := runtime.store.WorktreeLockFor(ctx, testWorktreeID)
	if err != nil || !found || lock.LaunchState != state.LaunchStateAdmitting || lock.LaunchID != "launch-first" {
		t.Fatalf("post-lost-ACK lock = %+v found=%v err=%v, want admitting/launch-first", lock, found, err)
	}

	// Mismatched fence retry MUST fail closed while admitting is still held.
	badFence := opts
	badFence.Generation = 99
	badFence.LaunchID = "launch-other"
	if _, err := claimWriterWithOptions(ctx, runtime, testWorktreeID, testRunID, "session-1", badFence); !errors.Is(err, state.ErrLaunchAlreadyActive) {
		t.Fatalf("mismatched fence during admitting = %v, want ErrLaunchAlreadyActive", err)
	}

	// Exact owner+fence retry after Control recovers MUST reconcile using the
	// original persisted launch-first and atomically advance to `starting`.
	recorder.statuses = nil
	retryOpts := opts
	retryOpts.LaunchID = "launch-retry-generated"
	admitted, err := claimWriterWithOptions(ctx, runtime, testWorktreeID, testRunID, "session-1", retryOpts)
	if err != nil {
		t.Fatalf("exact lost-ACK retry failed: %v", err)
	}
	if admitted.LaunchID != "launch-first" || admitted.LaunchState != state.LaunchStateStarting {
		t.Fatalf("reconciled lock = %+v, want launch-first/starting", admitted)
	}
	// Both Control requests must have carried the exact same launch-first ID.
	if len(recorder.bodies) != 2 || !strings.Contains(string(recorder.bodies[1]), `"launch_id":"launch-first"`) {
		t.Fatalf("retry did not replay persisted launch_id: bodies=%q", recorder.bodies)
	}

	// Once in `starting` (or `started`), any further launch attempt MUST fail
	// closed with ErrLaunchAlreadyActive.
	if _, err := claimWriterWithOptions(ctx, runtime, testWorktreeID, testRunID, "session-1", retryOpts); !errors.Is(err, state.ErrLaunchAlreadyActive) {
		t.Fatalf("second launch while starting = %v, want ErrLaunchAlreadyActive", err)
	}
	if err := runtime.store.TransitionWorktreeLockLaunchState(ctx, testWorktreeID, testRunID, "session-1", "launch-first", state.LaunchStateStarting, state.LaunchStateStarted); err != nil {
		t.Fatalf("transition starting->started: %v", err)
	}
	if _, err := claimWriterWithOptions(ctx, runtime, testWorktreeID, testRunID, "session-1", retryOpts); !errors.Is(err, state.ErrLaunchAlreadyActive) {
		t.Fatalf("second launch while started = %v, want ErrLaunchAlreadyActive", err)
	}
}

// P1-2: Two concurrent replays of the same `admitting` row across a reopened
// SQLite store where A wins Control+CAS (`starting`/`started`) and B receives a
// 409 conflict from Control MUST NEVER let B's rollback erase A's winner fence.
// Also verifies a direct 409 replay on an already-persisted admitting row does
// not treat replay rejection as proof that the original claim never landed.
func TestClaimConcurrentOverlapAndRestartPreservesWinnerFenceOn409(t *testing.T) {
	ack := worktreeAck()
	ack["state"] = "writer"
	ack["owner_run_id"] = testRunID
	ack["owner_session_id"] = "session-1"
	ack["outcome"] = "updated"

	var reqNum atomic.Int32
	bothInFlight := make(chan struct{})
	var inFlight atomic.Int32
	releaseLoser := make(chan struct{})
	var releaseLoserOnce sync.Once
	var bothInFlightOnce sync.Once
	t.Cleanup(func() {
		bothInFlightOnce.Do(func() { close(bothInFlight) })
		releaseLoserOnce.Do(func() { close(releaseLoser) })
	})
	const rendezvousTimeout = 5 * time.Second

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		n := reqNum.Add(1)
		switch n {
		case 1:
			// Initial attempt: lost ACK (502) leaves `admitting` row durable.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"bad_gateway"}`))
			return
		case 2, 3:
			// Concurrent overlap of A and B after store reopen.
			if inFlight.Add(1) == 2 {
				bothInFlightOnce.Do(func() { close(bothInFlight) })
			}
			select {
			case <-bothInFlight:
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
				return
			case <-time.After(rendezvousTimeout):
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			if n == 2 {
				w.Header().Set("content-type", "application/json")
				_ = json.NewEncoder(w).Encode(ack)
				return
			}
			// Delay loser B until A has won the `admitting -> starting` CAS.
			select {
			case <-releaseLoser:
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
				return
			case <-time.After(rendezvousTimeout):
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"worktree_claim_conflict"}`))
			return
		default:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"worktree_claim_conflict"}`))
		}
	}))
	defer server.Close()

	dbPath := filepath.Join(t.TempDir(), "state.db")
	openRT := func() *daemonRuntime {
		client, err := control.New(server.URL)
		if err != nil {
			t.Fatalf("control client: %v", err)
		}
		store, err := state.Open(dbPath)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		boundary := egress.New(scrubber.NewRegistry())
		token := "sym_instance_token_1234567890"
		if err := boundary.Register([]string{token}); err != nil {
			t.Fatalf("register token: %v", err)
		}
		return &daemonRuntime{
			client: client,
			store:  store,
			enrollment: &state.Enrollment{
				InstanceID:   testInstanceID,
				ControlURL:   server.URL,
				InstanceKind: "member",
			},
			token:    token,
			boundary: boundary,
		}
	}

	ctx := context.Background()
	opts := claimWriterOptions{
		LaunchID:           "launch-orig",
		ClaimID:            testInstanceID,
		Generation:         1,
		RuntimeEpoch:       2,
		HasEpoch:           true,
		ReconcileAdmitting: true,
	}

	// Process 1 crashes / exits after 502; close its store to simulate restart.
	rt1 := openRT()
	if _, err := claimWriterWithOptions(ctx, rt1, testWorktreeID, testRunID, "session-1", opts); err == nil {
		t.Fatal("expected initial 502 error")
	}
	_ = rt1.store.Close()

	// Reopen the store after restart and overlap callers A and B on the same
	// durable `admitting` row.
	rtRestart := openRT()
	defer rtRestart.store.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	type callResult struct {
		lock *state.WorktreeLock
		err  error
	}
	results := make([]callResult, 2)

	runReplay := func(idx int, replayLaunchID string) {
		defer wg.Done()
		replayOpts := opts
		replayOpts.LaunchID = replayLaunchID
		lock, err := claimWriterWithOptions(ctx, rtRestart, testWorktreeID, testRunID, "session-1", replayOpts)
		results[idx] = callResult{lock: lock, err: err}
		if err == nil {
			// Advance the winner to `started` before releasing the loser's 409 response.
			_ = rtRestart.store.TransitionWorktreeLockLaunchState(ctx, testWorktreeID, testRunID, "session-1", lock.LaunchID, state.LaunchStateStarting, state.LaunchStateStarted)
			releaseLoserOnce.Do(func() { close(releaseLoser) })
		}
	}

	go runReplay(0, "launch-replay-a")
	go runReplay(1, "launch-replay-b")

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(rendezvousTimeout):
		bothInFlightOnce.Do(func() { close(bothInFlight) })
		releaseLoserOnce.Do(func() { close(releaseLoser) })
		t.Fatal("timed out waiting for concurrent claim replay goroutines")
	}

	var winners, losers int
	for _, res := range results {
		if res.err == nil && res.lock != nil && res.lock.LaunchID == "launch-orig" {
			winners++
		} else if res.err != nil {
			losers++
		}
	}
	if winners != 1 || losers != 1 {
		t.Fatalf("expected exactly 1 winner and 1 loser, got results=%+v", results)
	}

	// Verify A's `started` fence survived B's 409 conflict completely intact.
	surviving, found, err := rtRestart.store.WorktreeLockFor(ctx, testWorktreeID)
	if err != nil || !found {
		t.Fatalf("winner lock was deleted by loser 409 replay: found=%v err=%v", found, err)
	}
	if surviving.LaunchID != "launch-orig" || surviving.LaunchState != state.LaunchStateStarted {
		t.Fatalf("surviving lock = %+v, want launch-orig/started", surviving)
	}

	// Direct AbortAdmittingWorktreeLock MUST also be a no-op against `started`
	// or mismatched launch_id.
	if err := rtRestart.store.AbortAdmittingWorktreeLock(ctx, testWorktreeID, testRunID, "session-1", "launch-orig"); err != nil {
		t.Fatalf("AbortAdmittingWorktreeLock: %v", err)
	}
	if stillThere, ok, err := rtRestart.store.WorktreeLockFor(ctx, testWorktreeID); err != nil || !ok || stillThere.LaunchState != state.LaunchStateStarted {
		t.Fatalf("AbortAdmittingWorktreeLock removed started fence: lock=%+v ok=%v err=%v", stillThere, ok, err)
	}
}
