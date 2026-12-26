package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const testReceiptRunID = "0193ac11-1234-7abc-8def-0123456789ab"
const testReceiptClaimID = "0193ac10-aaaa-7abc-8def-0123456789ab"
const testReceiptTaskID = "0193ad10-0000-7000-8000-000000000001"
const testReceiptWorktreeID = "0193ad10-0000-7000-8000-000000000002"
const testReceiptOID = "0123456789abcdef0123456789abcdef01234567"

func terminalTestBody(transitionID, stateLabel string) []byte {
	return []byte(fmt.Sprintf(`{"schema_version":"symmetry.v2.terminal_transition","claim_id":%q,"generation":1,"runtime_epoch":1,"state":%q,"transition_id":%q}`,
		testReceiptClaimID, stateLabel, transitionID))
}

func stopProofTestBody(switchID string) []byte {
	return []byte(fmt.Sprintf(`{"schema_version":"symmetry.v2.switch_receipt","switch_id":%q,"worktree_id":%q,"from_run_id":%q,"stop_proof":{"wait_stopped":true,"os_mechanism":"windows_job_object"},"fidelity":{"converted":false,"installed":false,"loaded":false,"losses":[]}}`,
		switchID, testReceiptWorktreeID, testReceiptRunID))
}

func stageReceiptTestBody(actionKey string) []byte {
	return []byte(fmt.Sprintf(`{"schema_version":"symmetry.v2.gdd_stage_receipt","task_id":%q,"stage":"review","subject_commit_oid":%q,"state":"succeeded","action_key":%q}`,
		testReceiptTaskID, testReceiptOID, actionKey))
}

type capturedRequest struct {
	Method        string
	Path          string
	Authorization string
	Idempotency   string
	Body          []byte
}

type recorder struct {
	mu       sync.Mutex
	requests []capturedRequest
	failures int
}

func (r *recorder) handler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}

		r.mu.Lock()
		r.requests = append(r.requests, capturedRequest{
			Method:        request.Method,
			Path:          request.URL.Path,
			Authorization: request.Header.Get("authorization"),
			Idempotency:   request.Header.Get("idempotency-key"),
			Body:          body,
		})

		status := http.StatusOK
		if r.failures > 0 {
			r.failures--
			status = http.StatusInternalServerError
		}
		r.mu.Unlock()

		writer.Header().Set("content-type", "application/json")
		writer.WriteHeader(status)
		// Echo the requested run_id and transition_id from /api/v2/runs/{run_id}/terminal/{transition_id}
		parts := strings.Split(strings.TrimPrefix(request.URL.Path, "/api/v2/runs/"), "/terminal/")
		runID, transitionID := "run-1", "transition-1"
		if len(parts) == 2 {
			runID, transitionID = parts[0], parts[1]
		}
		resp, _ := json.Marshal(map[string]any{
			"run_id":        runID,
			"transition_id": transitionID,
			"state":         "succeeded",
			"replayed":      false,
			"outcome":       "accepted",
		})
		_, _ = writer.Write(resp)
	}
}

func (r *recorder) snapshot() []capturedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]capturedRequest, len(r.requests))
	copy(out, r.requests)
	return out
}

type fixture struct {
	store   *state.Store
	path    string
	secrets *secrets.FileStore
	runner  *Runner
	secret  string
}

func newFixture(t *testing.T, recorder *recorder) *fixture {
	t.Helper()

	server := httptest.NewServer(recorder.handler(t))
	t.Cleanup(server.Close)

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}

	path := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	store.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
	t.Cleanup(func() { _ = store.Close() })

	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secret store: %v", err)
	}

	const instanceID = "0193ac10-1234-7abc-8def-0123456789ab"
	const token = "sym_inst_persisted_instance_token"
	ref := secrets.Ref(server.URL, instanceID)
	if err := secretStore.Set(context.Background(), ref, token); err != nil {
		t.Fatalf("store secret: %v", err)
	}

	digest := sha256.Sum256([]byte(token))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(24 * time.Hour),
		ControlURL:   server.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}

	return &fixture{
		store:   store,
		path:    path,
		secrets: secretStore,
		runner:  &Runner{Store: store, Secrets: secretStore, Client: client},
		secret:  token,
	}
}

func TestReplayDrainsPersistedTerminalReceiptAfterRestart(t *testing.T) {
	recorder := &recorder{}
	fixture := newFixture(t, recorder)

	body := terminalTestBody("transition-1", "succeeded")
	const runID = "0193ac11-1234-7abc-8def-0123456789ab"
	const transitionID = "transition-1"

	if err := fixture.store.StoreRecoveryReceipt(context.Background(), runID, transitionID, body); err != nil {
		t.Fatalf("store receipt: %v", err)
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "effect-1", TerminalKind(runID, transitionID), body); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Close and reopen SQLite BEFORE draining to simulate a genuine daemon crash/restart.
	if err := fixture.store.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}
	restarted, err := state.Open(fixture.path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer restarted.Close()

	runner := &Runner{Store: restarted, Secrets: fixture.secrets, Client: fixture.runner.Client}
	result, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if result.Acknowledged != 1 || result.Pending != 0 {
		t.Fatalf("unexpected result %+v", result)
	}

	requests := recorder.snapshot()
	if len(requests) != 1 {
		t.Fatalf("expected one control call, got %d", len(requests))
	}
	if requests[0].Method != http.MethodPut || requests[0].Path != "/api/v2/runs/"+runID+"/terminal/"+transitionID {
		t.Fatalf("unexpected request %+v", requests[0])
	}
	if requests[0].Authorization != "Bearer "+fixture.secret {
		t.Fatalf("unexpected authorization %q", requests[0].Authorization)
	}
	if requests[0].Idempotency != transitionID {
		t.Fatalf("unexpected idempotency key %q", requests[0].Idempotency)
	}
	if !bytes.Equal(requests[0].Body, body) {
		t.Fatalf("replay body changed: %q", requests[0].Body)
	}

	second := &Runner{Store: restarted, Secrets: fixture.secrets, Client: fixture.runner.Client}
	result, err = second.Run(context.Background())
	if err != nil {
		t.Fatalf("second replay: %v", err)
	}
	if result.Acknowledged != 0 || result.Pending != 0 {
		t.Fatalf("expected an empty queue after the ACK, got %+v", result)
	}
	if len(recorder.snapshot()) != 1 {
		t.Fatal("a restarted daemon must not resend an acknowledged receipt")
	}
}

func TestReplayKeepsTheReceiptPendingUntilControlConfirms(t *testing.T) {
	recorder := &recorder{failures: 1}
	fixture := newFixture(t, recorder)

	body := terminalTestBody("transition-1", "succeeded")
	const runID = "0193ac11-1234-7abc-8def-0123456789ab"
	const transitionID = "transition-1"

	if err := fixture.store.EnqueueOutbox(context.Background(), "effect-1", TerminalKind(runID, transitionID), body); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	if _, err := fixture.runner.Run(context.Background()); err == nil {
		t.Fatal("expected a transient control failure")
	}

	pending, err := fixture.store.PendingOutbox(context.Background(), 10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("unconfirmed receipt must stay pending: %+v", pending)
	}

	if err := fixture.store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	restarted, err := state.Open(fixture.path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer restarted.Close()

	second := &Runner{Store: restarted, Secrets: fixture.secrets, Client: fixture.runner.Client}
	result, err := second.Run(context.Background())
	if err != nil {
		t.Fatalf("second replay: %v", err)
	}
	if result.Acknowledged != 1 {
		t.Fatalf("expected the retried receipt to be acknowledged, got %+v", result)
	}

	requests := recorder.snapshot()
	if len(requests) != 2 {
		t.Fatalf("expected an identical retry, got %d calls", len(requests))
	}
	if !bytes.Equal(requests[0].Body, requests[1].Body) {
		t.Fatal("retry must resend the exact persisted bytes")
	}
}

func TestReplayRejectsAMismatchedSecret(t *testing.T) {
	recorder := &recorder{}
	fixture := newFixture(t, recorder)

	if err := fixture.secrets.Set(context.Background(), mustRef(fixture), "sym_inst_tampered"); err != nil {
		t.Fatalf("tamper secret: %v", err)
	}

	if _, err := fixture.runner.Run(context.Background()); err == nil {
		t.Fatal("expected the credential binding to fail")
	}
	if len(recorder.snapshot()) != 0 {
		t.Fatal("no control call may start with an unbound credential")
	}
}

func TestReplayRejectsUnknownEffectKinds(t *testing.T) {
	recorder := &recorder{}
	fixture := newFixture(t, recorder)

	const runID = "0193ac11-1234-7abc-8def-0123456789ab"
	const transitionID = "transition-after-unknown"
	body := terminalTestBody("transition-after-unknown", "succeeded")

	if err := fixture.store.EnqueueOutbox(context.Background(), "effect-unknown", "mystery_effect", []byte(`{}`)); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "effect-valid-after", TerminalKind(runID, transitionID), body); err != nil {
		t.Fatalf("enqueue valid: %v", err)
	}

	result, err := fixture.runner.Run(context.Background())
	if err == nil {
		t.Fatal("expected an unsupported kind error")
	}
	// Unknown item is deferred (reported as error, still pending) WITHOUT stranding the valid item after it.
	if result.Acknowledged != 1 || result.Deferred != 1 || result.Pending != 1 {
		t.Fatalf("unexpected partial drain result: %+v", result)
	}
	if len(recorder.snapshot()) != 1 {
		t.Fatalf("expected only the valid terminal receipt to reach Control, got %d", len(recorder.snapshot()))
	}
}

func TestReplayDrainsMoreThanOneBatchAndDispatchesStopAndEffectKinds(t *testing.T) {
	recorder := &recorder{}
	fixture := newFixture(t, recorder)

	for i := range 105 {
		runID := fmt.Sprintf("0193ac11-1234-7abc-8def-%012d", i)
		transitionID := fmt.Sprintf("transition-%03d", i)
		body := terminalTestBody(transitionID, "succeeded")
		if err := fixture.store.EnqueueOutbox(context.Background(), fmt.Sprintf("effect-%03d", i), TerminalKind(runID, transitionID), body); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "stop-1", StopProofKind("switch-1"), stopProofTestBody("switch-1")); err != nil {
		t.Fatalf("enqueue stop: %v", err)
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "gdd-1", EffectKind("action-1"), stageReceiptTestBody("action-1")); err != nil {
		t.Fatalf("enqueue effect: %v", err)
	}

	var handled []string
	fixture.runner.Limit = 25
	fixture.runner.ReceiptSubmit = func(_ context.Context, _ string, kind, id string, _ []byte) (bool, error) {
		handled = append(handled, kind+":"+id)
		return false, nil
	}

	result, err := fixture.runner.Run(context.Background())
	if err != nil {
		t.Fatalf("multi-batch replay: %v", err)
	}
	if result.Acknowledged != 107 || result.Pending != 0 {
		t.Fatalf("expected all 107 effects drained, got %+v", result)
	}
	if len(handled) != 2 || handled[0] != "stop_proof:switch-1" || handled[1] != "external_effect:action-1" {
		t.Fatalf("unexpected non-terminal receipts handled: %v", handled)
	}
}

func TestReplayRejectsMismatchedDestinationAndMalformedReceiptACK(t *testing.T) {
	recorder := &recorder{}
	fixture := newFixture(t, recorder)

	// Destination mismatch must fail BEFORE reading secret or sending any request.
	wrongServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("mismatched destination must never receive a request")
		w.WriteHeader(http.StatusOK)
	}))
	defer wrongServer.Close()
	wrongClient, err := control.New(wrongServer.URL)
	if err != nil {
		t.Fatalf("wrong client: %v", err)
	}
	wrongRunner := &Runner{Store: fixture.store, Secrets: fixture.secrets, Client: wrongClient}
	if _, err := wrongRunner.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match enrolled control URL") {
		t.Fatalf("expected destination mismatch error, got %v", err)
	}

	// Empty/wrong-ID 200 response must NOT acknowledge the local outbox row.
	badAckServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer badAckServer.Close()
	badClient, err := control.New(badAckServer.URL)
	if err != nil {
		t.Fatalf("bad client: %v", err)
	}

	const instanceID = "0193ac10-1234-7abc-8def-0123456789ab"
	ref := secrets.Ref(badAckServer.URL, instanceID)
	_ = fixture.secrets.Set(context.Background(), ref, fixture.secret)
	digest := sha256.Sum256([]byte(fixture.secret))
	_ = fixture.store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   badAckServer.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now(),
	})
	_ = fixture.store.EnqueueOutbox(context.Background(), "effect-bad-ack", TerminalKind("run-x", "trans-x"), stageReceiptTestBody("action-1"))

	badRunner := &Runner{Store: fixture.store, Secrets: fixture.secrets, Client: badClient}
	if _, err := badRunner.Run(context.Background()); err == nil {
		t.Fatal("expected malformed 200 {} receipt to be rejected")
	}
	pending, _ := fixture.store.PendingOutbox(context.Background(), 10)
	if len(pending) != 1 {
		t.Fatalf("local outbox row must remain pending after bad ACK, got %d", len(pending))
	}
}

func TestReplayEffectDispositionHookEnqueuesTerminalBeforeEffectAckAndHandles4xx(t *testing.T) {
	var (
		mu           sync.Mutex
		effectStatus = http.StatusOK
		terminals    []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
			mu.Lock()
			st := effectStatus
			mu.Unlock()
			if st != http.StatusOK {
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "ownership_lost"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			parts := strings.Split(r.URL.Path, "/")
			runID, transID := parts[len(parts)-3], parts[len(parts)-1]
			stateVal, _ := body["state"].(string)
			mu.Lock()
			terminals = append(terminals, runID+":"+stateVal)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"run_id": runID, "transition_id": transID, "state": stateVal, "replayed": false, "outcome": "accepted"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		instanceID = "0193ac10-1234-7abc-8def-0123456789ee"
		token      = "sym_inst_replay_hook_test_token_0000"
	)
	ref := secrets.Ref(server.URL, instanceID)
	_ = secretStore.Set(context.Background(), ref, token)
	digest := sha256.Sum256([]byte(token))
	_ = store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID: instanceID, SecretRef: ref, TokenSHA256: digest[:],
		ExpiresAt: time.Now().Add(time.Hour), ControlURL: server.URL, InstanceKind: "automation", EnrolledAt: time.Now(),
	})

	// 1. Hook error aborts BEFORE acknowledging the effect row.
	_ = store.EnqueueOutbox(context.Background(), "eff-1", EffectKind("act-1"), stageReceiptTestBody("act-replay-1"))
	failHookRunner := &Runner{
		Store: store, Secrets: secretStore, Client: client,
		OnEffectDisposition: func(_ context.Context, _ string, _ bool) error {
			return errors.New("terminal enqueue failed")
		},
	}
	if _, err := failHookRunner.Run(context.Background()); err == nil {
		t.Fatal("expected hook failure to fail replay")
	}
	pending, _ := store.PendingOutbox(context.Background(), 10)
	if len(pending) != 1 || pending[0].ID != "eff-1" {
		t.Fatalf("effect MUST remain pending when OnEffectDisposition fails, got %+v", pending)
	}

	// 2. Permanent 409 rejection invokes hook with accepted=false BEFORE retiring effect,
	//    and the same pass delivers the enqueued `failed` terminal transition.
	mu.Lock()
	effectStatus = http.StatusConflict
	mu.Unlock()
	runner := &Runner{
		Store: store, Secrets: secretStore, Client: client,
		OnEffectDisposition: func(ctx context.Context, actionKey string, accepted bool) error {
			st := "failed"
			if accepted {
				st = "succeeded"
			}
			const termRunID = "0193ac11-1234-7abc-8def-012345678909"
			const termTransID = "trans-409-r11"
			body := terminalTestBody(termTransID, st)
			return store.EnqueueOutbox(ctx, "term-"+actionKey, TerminalKind(termRunID, termTransID), body)
		},
	}
	res, err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("expected deferred error reporting permanent 409 retirement")
	}
	if res.Pending != 0 || res.Acknowledged != 1 {
		t.Fatalf("expected 409 effect retired and failed terminal delivered (pending=0, ack=1), got %+v", res)
	}
	mu.Lock()
	gotTerms := append([]string(nil), terminals...)
	mu.Unlock()
	if len(gotTerms) != 1 || gotTerms[0] != "0193ac11-1234-7abc-8def-012345678909:failed" {
		t.Fatalf("expected failed terminal delivered on 409 retirement, got %v", gotTerms)
	}
}

func TestReplayPreservesTypedStorageErrorAndSupportsCommitBeforeAckLoss(t *testing.T) {
	const instanceID = "0193ac10-1234-7abc-8def-0123456789ab"
	const runID = "0193ac11-1234-7abc-8def-0123456789ab"
	const transitionID = "transition-ack-loss"
	const secretToken = "sym_inst_commit_before_ack_loss_0123456789"
	body := []byte(`{"schema_version":"symmetry.v2.terminal_transition","generation":1,"claim_id":"0193ac10-aaaa-7abc-8def-0123456789ab","transition_id":"transition-ack-loss","state":"succeeded","runtime_epoch":0}`)

	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/") {
			if attempts == 1 {
				// Simulate Control committing the terminal decision then dropping the connection before ACK.
				hj, ok := w.(http.Hijacker)
				if ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"run_id":"` + runID + `","transition_id":"` + transitionID + `","state":"succeeded","replayed":true,"outcome":"replayed"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
	memSecrets, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	ref := secrets.Ref(server.URL, instanceID)
	_ = memSecrets.Set(context.Background(), ref, secretToken)
	digest := sha256.Sum256([]byte(secretToken))
	_ = store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   server.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now(),
	})
	_ = store.StoreRecoveryReceipt(context.Background(), runID, transitionID, body)
	_ = store.EnqueueOutbox(context.Background(), "eff-ack-loss", TerminalKind(runID, transitionID), body)
	_ = store.Close()

	// Reopen SQLite and run first recovery (Control commits then drops reply).
	reopened, err := state.Open(path)
	if err != nil {
		t.Fatalf("reopen 1: %v", err)
	}
	client, err := control.New(server.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	runner := &Runner{Store: reopened, Secrets: memSecrets, Client: client}
	if _, err := runner.Run(context.Background()); err == nil {
		t.Fatal("expected first run to fail when ACK is lost")
	}
	_ = reopened.Close()

	// Reopen SQLite a second time; replay receives replayed=true and clears outbox.
	reopened2, err := state.Open(path)
	if err != nil {
		t.Fatalf("reopen 2: %v", err)
	}
	defer reopened2.Close()
	runner2 := &Runner{Store: reopened2, Secrets: memSecrets, Client: client}
	res, err := runner2.Run(context.Background())
	if err != nil {
		t.Fatalf("second recovery after ACK loss failed: %v", err)
	}
	if res.Acknowledged != 1 || res.Replayed != 1 || res.Pending != 0 {
		t.Fatalf("unexpected recovery result after ACK loss: %+v", res)
	}

	// Verify StopProof and ExternalEffect receipts drain via production control.Client (no test-injected ReceiptSubmit).
	var receiptPaths []string
	receiptServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receiptPaths = append(receiptPaths, r.Method+" "+r.URL.Path)
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/receipts/stop-proof/"):
			_, _ = w.Write([]byte(`{"kind":"stop_proof","id":"switch-prod","replayed":false,"outcome":"accepted"}`))
		case strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			_, _ = w.Write([]byte(`{"kind":"external_effect","id":"action-prod","replayed":false,"outcome":"accepted"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer receiptServer.Close()

	path2 := filepath.Join(t.TempDir(), "state-receipts.db")
	store2, err := state.Open(path2)
	if err != nil {
		t.Fatalf("open store2: %v", err)
	}
	store2.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
	defer store2.Close()
	ref2 := secrets.Ref(receiptServer.URL, instanceID)
	_ = memSecrets.Set(context.Background(), ref2, secretToken)
	_ = store2.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref2,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   receiptServer.URL,
		InstanceKind: "member",
		EnrolledAt:   time.Now(),
	})
	_ = store2.EnqueueOutbox(context.Background(), "stop-prod", StopProofKind("switch-prod"), stopProofTestBody("0193ad10-0000-7000-8000-0000000000aa"))
	_ = store2.EnqueueOutbox(context.Background(), "eff-prod", EffectKind("action-prod"), stageReceiptTestBody("action-1"))
	client2, err := control.New(receiptServer.URL)
	if err != nil {
		t.Fatalf("client2: %v", err)
	}
	runner3 := &Runner{Store: store2, Secrets: memSecrets, Client: client2}
	res3, err := runner3.Run(context.Background())
	if err != nil {
		t.Fatalf("production stop/effect recovery failed: %v", err)
	}
	if res3.Acknowledged != 2 || res3.Pending != 0 || len(receiptPaths) != 2 {
		t.Fatalf("expected 2 production receipts acknowledged, got %+v paths=%v", res3, receiptPaths)
	}

	// Verify ErrDiskFull during PendingOutboxAfter and PendingOutboxCount preserves errors.Is through replay.Run.
	readErrStore := &failingReadStore{Store: store2, failAfter: state.ErrDiskFull}
	runnerReadErr := &Runner{Store: readErrStore, Secrets: memSecrets, Client: client2}
	if _, err := runnerReadErr.Run(context.Background()); !errors.Is(err, state.ErrDiskFull) {
		t.Fatalf("expected ErrDiskFull from PendingOutboxAfter through replay.Run, got %v", err)
	}

	countErrStore := &failingReadStore{Store: store2, failCount: state.ErrDiskFull}
	runnerCountErr := &Runner{Store: countErrStore, Secrets: memSecrets, Client: client2}
	if _, err := runnerCountErr.Run(context.Background()); !errors.Is(err, state.ErrDiskFull) {
		t.Fatalf("expected ErrDiskFull from PendingOutboxCount through replay.Run, got %v", err)
	}
}

type failingReadStore struct {
	*state.Store
	failAfter error
	failCount error
}

func (f *failingReadStore) PendingOutboxAfter(ctx context.Context, afterSeq int64, limit int) ([]state.OutboxItem, error) {
	if f.failAfter != nil {
		return nil, f.failAfter
	}
	return f.Store.PendingOutboxAfter(ctx, afterSeq, limit)
}

func (f *failingReadStore) PendingOutboxCount(ctx context.Context) (int, error) {
	if f.failCount != nil {
		return 0, f.failCount
	}
	return f.Store.PendingOutboxCount(ctx)
}

func mustRef(fixture *fixture) string {
	enrollment, err := fixture.store.Enrollment(context.Background())
	if err != nil || enrollment == nil {
		return ""
	}
	return enrollment.SecretRef
}

func TestReplayPreservesOutboxAndDeferredBindingOn401And403RefreshableAuthFailures(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		code           string
		actionKey      string
		initialToken   string
		refreshedToken string
	}{
		{
			name:           "403_group_revalidation_required_then_refresh_then_200",
			status:         http.StatusForbidden,
			code:           "group_revalidation_required",
			actionKey:      "gdd:stage:review:r12_403_refresh",
			initialToken:   "sym_inst_r12_403_initial_token_00000",
			refreshedToken: "sym_inst_r12_403_refreshed_token_000",
		},
		{
			name:           "401_credential_expired_then_rotation_then_200",
			status:         http.StatusUnauthorized,
			code:           "credential_expired",
			actionKey:      "gdd:stage:review:r12_401_rotate",
			initialToken:   "sym_inst_r12_401_expired_token_00000",
			refreshedToken: "sym_inst_r12_401_rotated_token_00000",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu              sync.Mutex
				expectedToken   = tc.refreshedToken
				effectAttempts  int
				acceptedEffects []string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "application/json")
				if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/") {
					http.NotFound(w, r)
					return
				}
				key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
				mu.Lock()
				effectAttempts++
				wantAuth := "Bearer " + expectedToken
				mu.Unlock()
				if r.Header.Get("authorization") != wantAuth {
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": tc.code})
					return
				}
				mu.Lock()
				acceptedEffects = append(acceptedEffects, key)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted"})
			}))
			defer server.Close()

			client, err := control.New(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
			secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
			if err != nil {
				t.Fatal(err)
			}

			const instanceID = "0193ac10-1234-7abc-8def-0123456789f1"
			ref := secrets.Ref(server.URL, instanceID)
			if err := secretStore.Set(context.Background(), ref, tc.initialToken); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(tc.initialToken))
			enrollment := state.Enrollment{
				InstanceID:   instanceID,
				SecretRef:    ref,
				TokenSHA256:  digest[:],
				ExpiresAt:    time.Now().Add(time.Hour),
				ControlURL:   server.URL,
				InstanceKind: "automation",
				EnrolledAt:   time.Now(),
			}
			if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
				t.Fatal(err)
			}
			// Persist deferred `gdd_settlement:<actionKey>` binding + effect outbox row.
			settlementKey := "gdd_settlement:" + tc.actionKey
			if err := store.UpsertExternalEffectJournal(context.Background(), state.ExternalEffectJournal{
				ActionKey:       settlementKey,
				Kind:            "gdd_stage_settlement",
				Phase:           "pending_receipt",
				State:           "pending",
				DestinationJSON: `{"run_id":"0193ac11-1234-7abc-8def-012345678911","claim_id":"0193ac11-1234-7abc-8def-012345678912","generation":1,"runtime_epoch":0}`,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.EnqueueOutbox(context.Background(), "eff-r12", EffectKind(tc.actionKey), stageReceiptTestBody("action-1")); err != nil {
				t.Fatal(err)
			}

			var failHookCalls, okHookCalls int
			runner := &Runner{
				Store: store, Secrets: secretStore, Client: client,
				OnEffectDisposition: func(_ context.Context, _ string, accepted bool) error {
					if accepted {
						okHookCalls++
					} else {
						failHookCalls++
					}
					return nil
				},
			}

			// Pass 1: refreshable 401/403 MUST NOT retire the effect or invoke the failure hook.
			res1, err := runner.Run(context.Background())
			if err == nil {
				t.Fatalf("expected %d %s error on pass 1", tc.status, tc.code)
			}
			if res1.Pending != 1 || res1.Acknowledged != 0 || failHookCalls != 0 || okHookCalls != 0 {
				t.Fatalf("outbox row MUST stay pending with 0 hook calls on %d %s, got res=%+v failHooks=%d okHooks=%d",
					tc.status, tc.code, res1, failHookCalls, okHookCalls)
			}
			binding, err := store.GetExternalEffectJournal(context.Background(), settlementKey)
			if err != nil || binding == nil || binding.Phase != "pending_receipt" {
				t.Fatalf("deferred binding MUST remain intact after %d %s, got %+v err=%v", tc.status, tc.code, binding, err)
			}

			// Same-scope token refresh/rotation on the same enrollment.
			if err := secretStore.Set(context.Background(), ref, tc.refreshedToken); err != nil {
				t.Fatal(err)
			}
			newDigest := sha256.Sum256([]byte(tc.refreshedToken))
			enrollment.TokenSHA256 = newDigest[:]
			if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
				t.Fatal(err)
			}

			// Pass 2: after refresh, recovery delivers and acknowledges the preserved effect!
			res2, err := runner.Run(context.Background())
			if err != nil {
				t.Fatalf("pass 2 after credential refresh failed: %v", err)
			}
			if res2.Acknowledged != 1 || res2.Pending != 0 || failHookCalls != 0 || okHookCalls != 1 {
				t.Fatalf("expected preserved effect accepted after refresh, got res=%+v failHooks=%d okHooks=%d",
					res2, failHookCalls, okHookCalls)
			}
			mu.Lock()
			gotAttempts, gotAccepted := effectAttempts, append([]string(nil), acceptedEffects...)
			mu.Unlock()
			if gotAttempts != 2 || len(gotAccepted) != 1 || gotAccepted[0] != tc.actionKey {
				t.Fatalf("expected 2 effect attempts and 1 accepted effect %q, got attempts=%d accepted=%v",
					tc.actionKey, gotAttempts, gotAccepted)
			}
		})
	}
}

func TestReplayTerminalGraceExpiredDoesNotFakeAckOrBlockLaterOutboxItems(t *testing.T) {
	var (
		mu              sync.Mutex
		acceptedEffects []string
		terminalHits    int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
			mu.Lock()
			acceptedEffects = append(acceptedEffects, key)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "external_effect", "id": key, "replayed": true, "outcome": "replayed"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			mu.Lock()
			terminalHits++
			mu.Unlock()
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "terminal_grace_expired"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		instanceID = "0193ac10-1234-7abc-8def-0123456789f2"
		token      = "sym_inst_r12_terminal_grace_token_00"
		run1       = "0193ac11-1234-7abc-8def-012345678921"
		trans1     = "gdd-term-r12-grace-expired"
	)
	ref := secrets.Ref(server.URL, instanceID)
	_ = secretStore.Set(context.Background(), ref, token)
	digest := sha256.Sum256([]byte(token))
	_ = store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID: instanceID, SecretRef: ref, TokenSHA256: digest[:],
		ExpiresAt: time.Now().Add(time.Hour), ControlURL: server.URL, InstanceKind: "automation", EnrolledAt: time.Now(),
	})

	// Pass 1: Effect 1 is accepted (200 replayed) and enqueues deferred Terminal 1,
	// which receives 409 terminal_grace_expired (reported unresolved, NOT faked as acked).
	_ = store.EnqueueOutbox(context.Background(), "eff-1", EffectKind("act-r12-1"), stageReceiptTestBody("act-r12-1"))
	runner := &Runner{
		Store: store, Secrets: secretStore, Client: client,
		OnEffectDisposition: func(ctx context.Context, actionKey string, accepted bool) error {
			if actionKey != "act-r12-1" || !accepted {
				return nil
			}
			return store.EnqueueOutbox(ctx, "term-1", TerminalKind(run1, trans1), terminalTestBody(trans1, "succeeded"))
		},
	}
	res1, err := runner.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "terminal_grace_expired") {
		t.Fatalf("expected unresolved terminal_grace_expired error on pass 1, got %v", err)
	}
	if res1.Acknowledged != 1 || res1.Pending != 1 || res1.Expired != 1 {
		t.Fatalf("expected effect 1 acked and terminal 1 unresolved/pending (NOT faked as acked), got %+v", res1)
	}

	// Pass 2: A later independent Effect 2 is queued behind the expired Terminal 1.
	// Recovery MUST surface Terminal 1 as unresolved AND still reach + acknowledge Effect 2!
	_ = store.EnqueueOutbox(context.Background(), "eff-2", EffectKind("act-r12-2"), stageReceiptTestBody("act-r12-2"))
	res2, err := runner.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "terminal_grace_expired") {
		t.Fatalf("expected unresolved terminal_grace_expired error on pass 2, got %v", err)
	}
	if res2.Acknowledged != 1 || res2.Pending != 1 || res2.Expired != 1 {
		t.Fatalf("expected Effect 2 acknowledged while expired Terminal 1 remains pending/unresolved, got %+v", res2)
	}
	mu.Lock()
	gotEffects := append([]string(nil), acceptedEffects...)
	gotTermHits := terminalHits
	mu.Unlock()
	if len(gotEffects) != 2 || gotEffects[0] != "act-r12-1" || gotEffects[1] != "act-r12-2" {
		t.Fatalf("expected both act-r12-1 and act-r12-2 accepted without head-of-line blocking, got %v", gotEffects)
	}
	if gotTermHits != 2 {
		t.Fatalf("expected 1 terminal attempt per pass (no duplicate follow-up retry in same pass), got %d", gotTermHits)
	}
}

func TestReplayTerminalAlreadySettledAcksRowAndProcessesLaterOutboxItems(t *testing.T) {
	var (
		mu        sync.Mutex
		terminals []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "/terminal/") {
			http.NotFound(w, r)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v2/runs/"), "/terminal/")
		transitionID := ""
		if len(parts) == 2 {
			transitionID = parts[1]
		}
		mu.Lock()
		terminals = append(terminals, transitionID)
		mu.Unlock()
		if transitionID == "end-old-pending" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "terminal_already_settled"})
			return
		}
		runID := parts[0]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"run_id":        runID,
			"transition_id": transitionID,
			"state":         "stopped",
			"replayed":      false,
			"outcome":       "accepted",
		})
	}))
	defer server.Close()

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	const (
		instanceID = "0193ac10-1234-7abc-8def-0123456789f3"
		token      = "sym_inst_r12_terminal_settled_token_0"
		runID      = "0193ac11-1234-7abc-8def-012345678922"
	)
	ref := secrets.Ref(server.URL, instanceID)
	_ = secretStore.Set(context.Background(), ref, token)
	digest := sha256.Sum256([]byte(token))
	_ = store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID: instanceID, SecretRef: ref, TokenSHA256: digest[:],
		ExpiresAt: time.Now().Add(time.Hour), ControlURL: server.URL, InstanceKind: "automation", EnrolledAt: time.Now(),
	})

	_ = store.EnqueueOutbox(context.Background(), "term-old", TerminalKind(runID, "end-old-pending"), terminalTestBody("end-old-pending", "failed"))
	_ = store.EnqueueOutbox(context.Background(), "term-new", TerminalKind(runID, "switch-stop-new"), terminalTestBody("switch-stop-new", "stopped"))

	runner := &Runner{Store: store, Secrets: secretStore, Client: client}
	result, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("already-settled terminal must not block replay: %v", err)
	}
	if result.Acknowledged != 2 || result.Pending != 0 {
		t.Fatalf("replay result = %+v, want both rows acknowledged and none pending", result)
	}
	mu.Lock()
	got := append([]string(nil), terminals...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "end-old-pending" || got[1] != "switch-stop-new" {
		t.Fatalf("terminal attempts = %v, want [end-old-pending switch-stop-new]", got)
	}
	count, err := store.PendingOutboxCount(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("pending outbox count = %d err=%v, want 0", count, err)
	}
}
