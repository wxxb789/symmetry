package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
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

	var out bytes.Buffer
	runner := &Runner{Store: store, Secrets: secretStore, Client: client, Out: &out}
	result, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("already-settled terminal must not block replay: %v", err)
	}
	if result.Acknowledged != 2 || result.Pending != 0 {
		t.Fatalf("replay result = %+v, want both rows acknowledged and none pending", result)
	}
	if result.Replayed != 0 {
		t.Fatalf("replay result = %+v, want already-settled rows not counted as replayed", result)
	}
	if !strings.Contains(out.String(), "settled term-old") || strings.Contains(out.String(), "replayed term-old") {
		t.Fatalf("replay output = %q, want already-settled terminal labelled settled, not replayed", out.String())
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
