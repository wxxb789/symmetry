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

	body := []byte(`{"claim_id":"0193ac10-aaaa-7abc-8def-0123456789ab","generation":1,"schema_version":"symmetry.v2.terminal_transition","state":"succeeded","transition_id":"transition-1"}`)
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

	body := []byte(`{"claim_id":"0193ac10-aaaa-7abc-8def-0123456789ab","generation":1,"state":"succeeded","transition_id":"transition-1"}`)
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
	body := []byte(`{"claim_id":"0193ac10-aaaa-7abc-8def-0123456789ab","generation":1,"state":"succeeded","transition_id":"transition-after-unknown"}`)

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
		body := []byte(fmt.Sprintf(`{"transition_id":"%s","state":"succeeded"}`, transitionID))
		if err := fixture.store.EnqueueOutbox(context.Background(), fmt.Sprintf("effect-%03d", i), TerminalKind(runID, transitionID), body); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "stop-1", StopProofKind("switch-1"), []byte(`{"wait_stopped":true}`)); err != nil {
		t.Fatalf("enqueue stop: %v", err)
	}
	if err := fixture.store.EnqueueOutbox(context.Background(), "gdd-1", EffectKind("action-1"), []byte(`{"state":"succeeded"}`)); err != nil {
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
	_ = fixture.store.EnqueueOutbox(context.Background(), "effect-bad-ack", TerminalKind("run-x", "trans-x"), []byte(`{"state":"succeeded"}`))

	badRunner := &Runner{Store: fixture.store, Secrets: fixture.secrets, Client: badClient}
	if _, err := badRunner.Run(context.Background()); err == nil {
		t.Fatal("expected malformed 200 {} receipt to be rejected")
	}
	pending, _ := fixture.store.PendingOutbox(context.Background(), 10)
	if len(pending) != 1 {
		t.Fatalf("local outbox row must remain pending after bad ACK, got %d", len(pending))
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
	_ = store2.EnqueueOutbox(context.Background(), "stop-prod", StopProofKind("switch-prod"), []byte(`{"wait_stopped":true}`))
	_ = store2.EnqueueOutbox(context.Background(), "eff-prod", EffectKind("action-prod"), []byte(`{"state":"succeeded"}`))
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

func (f *failingReadStore) PendingOutboxAfter(ctx context.Context, afterCreatedAt time.Time, afterID string, limit int) ([]state.OutboxItem, error) {
	if f.failAfter != nil {
		return nil, f.failAfter
	}
	return f.Store.PendingOutboxAfter(ctx, afterCreatedAt, afterID, limit)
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
