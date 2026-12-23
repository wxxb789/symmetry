package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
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

func newR13ReplayFixture(t *testing.T, handler http.HandlerFunc) (*state.Store, *secrets.FileStore, *control.Client) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	store.SetOutboxScrubber(func(p []byte) ([]byte, error) { return p, nil })
	t.Cleanup(func() { _ = store.Close() })

	secretStore, err := secrets.NewFileStore(filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatalf("secret store: %v", err)
	}
	const (
		instanceID = "0193ac10-1234-7abc-8def-0123456789f3"
		token      = "sym_inst_r13_replay_test_token_00000"
	)
	ref := secrets.Ref(server.URL, instanceID)
	if err := secretStore.Set(context.Background(), ref, token); err != nil {
		t.Fatalf("store secret: %v", err)
	}
	digest := sha256.Sum256([]byte(token))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    ref,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   server.URL,
		InstanceKind: "automation",
		EnrolledAt:   time.Now(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	return store, secretStore, client
}

func TestReplayRetiresWrongInstance403WithoutBlockingLaterEffects(t *testing.T) {
	if IsRefreshableAuthRejection(&control.APIError{Status: http.StatusForbidden, Code: "unauthorized_credential_class"}) {
		t.Fatal("403 unauthorized_credential_class must NOT be classified as refreshable auth")
	}
	if !IsPermanentClientRejection(&control.APIError{Status: http.StatusForbidden, Code: "unauthorized_credential_class"}) {
		t.Fatal("403 unauthorized_credential_class must be classified as a permanent client rejection")
	}
	for _, err := range []error{
		&control.APIError{Status: http.StatusUnauthorized, Code: "credential_expired"},
		&control.APIError{Status: http.StatusForbidden, Code: "group_revalidation_required"},
		&control.APIError{Status: http.StatusForbidden, Code: "credential_expired"},
		&control.APIError{Status: http.StatusForbidden, Code: "revalidation_required"},
	} {
		if !IsRefreshableAuthRejection(err) || IsPermanentClientRejection(err) {
			t.Fatalf("expected refreshable non-permanent classification for %v", err)
		}
	}

	var (
		mu              sync.Mutex
		acceptedEffects []string
		rejectedEffects []string
	)
	store, secretStore, client := newR13ReplayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/") {
			http.NotFound(w, r)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/api/v2/receipts/effects/")
		if key == "act-r13-wrong-instance" {
			mu.Lock()
			rejectedEffects = append(rejectedEffects, key)
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized_credential_class"})
			return
		}
		mu.Lock()
		acceptedEffects = append(acceptedEffects, key)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "external_effect", "id": key, "replayed": false, "outcome": "accepted",
		})
	})

	if err := store.EnqueueOutbox(context.Background(), "eff-1-wrong", EffectKind("act-r13-wrong-instance"), stageReceiptTestBody("act-r13-wrong-instance")); err != nil {
		t.Fatal(err)
	}
	if err := store.EnqueueOutbox(context.Background(), "eff-2-ok", EffectKind("act-r13-independent-ok"), stageReceiptTestBody("act-r13-independent-ok")); err != nil {
		t.Fatal(err)
	}

	var hookEvents []string
	runner := &Runner{
		Store:   store,
		Secrets: secretStore,
		Client:  client,
		OnEffectDisposition: func(_ context.Context, actionKey string, accepted bool) error {
			stateLabel := "rejected"
			if accepted {
				stateLabel = "accepted"
			}
			hookEvents = append(hookEvents, actionKey+":"+stateLabel)
			return nil
		},
	}

	res, err := runner.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unauthorized_credential_class") {
		t.Fatalf("expected retired unauthorized_credential_class error, got %v", err)
	}
	if res.Acknowledged != 1 || res.Pending != 0 {
		t.Fatalf("expected wrong-instance 403 retired and independent effect acknowledged (ack=1, pending=0), got %+v", res)
	}
	mu.Lock()
	gotRejected := append([]string(nil), rejectedEffects...)
	gotAccepted := append([]string(nil), acceptedEffects...)
	mu.Unlock()
	if len(gotRejected) != 1 || gotRejected[0] != "act-r13-wrong-instance" {
		t.Fatalf("expected wrong-instance effect attempted once, got %v", gotRejected)
	}
	if len(gotAccepted) != 1 || gotAccepted[0] != "act-r13-independent-ok" {
		t.Fatalf("expected subsequent independent effect acknowledged, got %v", gotAccepted)
	}
	if len(hookEvents) != 2 || hookEvents[0] != "act-r13-wrong-instance:rejected" || hookEvents[1] != "act-r13-independent-ok:accepted" {
		t.Fatalf("unexpected effect disposition hook sequence: %v", hookEvents)
	}
}

func TestReplayPreservesExpiredTerminalDiagnosticWhenLaterItemFails(t *testing.T) {
	const (
		run1   = "0193ac11-1234-7abc-8def-012345678931"
		trans1 = "gdd-term-r13-expired-first"
	)
	store, secretStore, client := newR13ReplayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/terminal/"):
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "terminal_grace_expired"})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unavailable"})
		default:
			http.NotFound(w, r)
		}
	})

	if err := store.EnqueueOutbox(context.Background(), "01-term-expired", TerminalKind(run1, trans1), terminalTestBody(trans1, "succeeded")); err != nil {
		t.Fatal(err)
	}
	if err := store.EnqueueOutbox(context.Background(), "02-eff-503", EffectKind("act-r13-503"), stageReceiptTestBody("act-r13-503")); err != nil {
		t.Fatal(err)
	}
	if err := store.EnqueueOutbox(context.Background(), "03-eff-after-503", EffectKind("act-r13-after-503"), stageReceiptTestBody("act-r13-after-503")); err != nil {
		t.Fatal(err)
	}

	runner := &Runner{Store: store, Secrets: secretStore, Client: client}
	res, err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("expected error combining expired terminal diagnostic and 503 failure")
	}
	msg := err.Error()
	if !strings.Contains(msg, "terminal_grace_expired") {
		t.Fatalf("returned error dropped terminal_grace_expired diagnostic: %v", err)
	}
	if !strings.Contains(msg, "503") || !strings.Contains(msg, "unavailable") {
		t.Fatalf("returned error missing 503 unavailable failure: %v", err)
	}
	if res.Expired != 1 || res.Acknowledged != 0 || res.Pending != 3 {
		t.Fatalf("expected fail-fast with Expired=1, Acknowledged=0, Pending=3, got %+v", res)
	}
}

func TestReplayKeepsUnreadable403EffectPendingForRetry(t *testing.T) {
	unreadable403 := &control.APIError{
		Status:      http.StatusForbidden,
		BodyReadErr: io.ErrUnexpectedEOF,
	}
	if IsPermanentClientRejection(unreadable403) {
		t.Fatal("unreadable-body 403 must NOT be classified as a permanent client rejection")
	}

	store, secretStore, client := newR13ReplayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "128")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"group_re`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, hErr := hj.Hijack(); hErr == nil {
				_ = conn.Close()
			}
		}
	})

	if err := store.EnqueueOutbox(context.Background(), "eff-r14-unreadable-403", EffectKind("act-r14-unreadable-403"), stageReceiptTestBody("act-r14-unreadable-403")); err != nil {
		t.Fatal(err)
	}

	var hookCalled bool
	runner := &Runner{
		Store:   store,
		Secrets: secretStore,
		Client:  client,
		OnEffectDisposition: func(_ context.Context, _ string, _ bool) error {
			hookCalled = true
			return nil
		},
	}

	res, err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("expected error on unreadable-body 403 receipt response")
	}
	var apiErr *control.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.BodyReadErr == nil {
		t.Fatalf("expected APIError(403) with BodyReadErr, got %v", err)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected wrapped io.ErrUnexpectedEOF via Unwrap, got %v", err)
	}
	if hookCalled {
		t.Fatal("unreadable-body 403 must NOT invoke OnEffectDisposition or retire the receipt")
	}
	if res.Acknowledged != 0 || res.Pending != 1 {
		t.Fatalf("expected unreadable-body 403 receipt kept pending (ack=0, pending=1), got %+v", res)
	}
}

func TestReplayOnReceiptAcceptedRunsOnlyAfterControlAcceptanceAndBlocksAckOnHookError(t *testing.T) {
	const switchID = "0193ad20-0000-7000-8000-000000000310"
	var rejectFirst sync.Once
	store, secretStore, client := newR13ReplayFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.Method != http.MethodPut || r.URL.Path != "/api/v2/receipts/stop-proof/"+switchID {
			http.NotFound(w, r)
			return
		}
		rejected := false
		rejectFirst.Do(func() {
			rejected = true
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "ownership_lost"})
		})
		if rejected {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "stop_proof", "id": switchID, "replayed": false, "outcome": "accepted",
		})
	})
	if err := store.EnqueueOutbox(context.Background(), "sp-1", StopProofKind(switchID), stopProofTestBody(switchID)); err != nil {
		t.Fatal(err)
	}

	var hookCalls int
	hookErr := errors.New("local ack failed")
	runner := &Runner{
		Store:   store,
		Secrets: secretStore,
		Client:  client,
		OnReceiptAccepted: func(_ context.Context, kind, id string, _ []byte) error {
			hookCalls++
			if kind != StopProofKindPrefix || id != switchID {
				t.Errorf("unexpected hook args: %q %q", kind, id)
			}
			return hookErr
		},
	}

	// 1. Control rejects -> hook MUST NOT run and outbox stays pending.
	if res, err := runner.Run(context.Background()); err == nil || hookCalls != 0 || res.Pending != 1 {
		t.Fatalf("rejected stop-proof should not invoke hook: res=%+v err=%v hookCalls=%d", res, err, hookCalls)
	}
	// 2. Control accepts, hook errors -> outbox MUST remain pending so retry runs again.
	if res, err := runner.Run(context.Background()); err == nil || hookCalls != 1 || res.Pending != 1 {
		t.Fatalf("hook error should keep outbox pending: res=%+v err=%v hookCalls=%d", res, err, hookCalls)
	}
	// 3. Hook succeeds -> outbox is acknowledged cleanly.
	hookErr = nil
	if res, err := runner.Run(context.Background()); err != nil || hookCalls != 2 || res.Acknowledged != 1 || res.Pending != 0 {
		t.Fatalf("accepted stop-proof with ok hook should ack: res=%+v err=%v hookCalls=%d", res, err, hookCalls)
	}
}
