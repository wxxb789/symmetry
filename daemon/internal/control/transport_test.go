package control

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
)

func TestClientEnforcesContractAtTheSeam(t *testing.T) {
	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("fake control: %v", err)
	}
	defer fake.Close()
	fake.HandleJSON(http.MethodPost, "/api/v2/instances/enroll", "enroll-request", http.StatusOK, map[string]any{
		"schema_version":   "symmetry.v2.enroll_response",
		"instance_id":      "0193ac10-1234-7abc-8def-0123456789ab",
		"instance_token":   "sym_inst_abcdefghijklmnopqrstuvwxyz012345",
		"token_expires_at": "2027-03-09T14:06:02Z",
	})
	fake.HandleJSON(http.MethodPost, "/api/v2/runs/0193ad11-0000-7000-8000-000000000011/turns", "start-turn-request", http.StatusOK, map[string]any{})
	fake.Handle(http.MethodPut, "/api/v2/runs/0193ad11-0000-7000-8000-000000000011/steer/0193ad11-0000-7000-8000-000000000022/unapplied", "steer-unapplied-request", func(contractfake.Request) (int, []byte) {
		return http.StatusNoContent, nil
	})

	client, err := New(fake.URL())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if _, err := client.Enroll(context.Background(), "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", EnrollAttrs{
		InstanceKind:       "member",
		Hostname:           "eng-ws",
		OS:                 "windows",
		Arch:               "amd64",
		MachineFingerprint: "machine:abcdef012345",
	}); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	redaction := int64(1)
	before := len(fake.Requests())
	if _, err := client.StartTurnWithReceipt(context.Background(), "run-token", "0193ad11-0000-7000-8000-000000000011", StartTurnRequest{
		TurnID:     "turn-1",
		ClaimID:    "0193ad11-0000-7000-8000-000000000033",
		Generation: 1,
	}); err == nil {
		t.Fatal("expected pre-send schema rejection for missing redaction_version")
	}
	if len(fake.Requests()) != before {
		t.Fatal("invalid request reached the wire")
	}

	if _, err := client.StartTurnWithReceipt(context.Background(), "run-token", "0193ad11-0000-7000-8000-000000000011", StartTurnRequest{
		TurnID:           "turn-1",
		SteerMode:        "next_turn",
		RedactionVersion: &redaction,
		RuntimeEpoch:     2,
		ClaimID:          "0193ad11-0000-7000-8000-000000000033",
		Generation:       1,
	}); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if err := client.SteerUnapplied(context.Background(), "run-token", "0193ad11-0000-7000-8000-000000000011", "0193ad11-0000-7000-8000-000000000022", SteerUnappliedRequest{
		TurnID:       "turn-1",
		Status:       "rejected",
		RuntimeEpoch: 2,
		ClaimID:      "0193ad11-0000-7000-8000-000000000033",
		Generation:   1,
	}); err != nil {
		t.Fatalf("steer unapplied: %v", err)
	}

	if violations := fake.Violations(); len(violations) != 0 {
		t.Fatalf("contract violations: %v", violations)
	}
	requests := fake.Requests()
	if len(requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(requests))
	}
	for _, request := range requests {
		if got := request.Header.Get(gen.ProtocolVersionHeader); got != gen.ProtocolVersion {
			t.Fatalf("%s %s protocol version = %q", request.Method, request.Path, got)
		}
	}
}

func TestProtocolErrorDispositionComesFromOneClassifier(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		retry gen.RetryDisposition
		perm  bool
		ambig bool
	}{
		{name: "transport", err: &ProtocolError{Cause: errors.New("dial refused")}, retry: gen.RetryBackoff, ambig: true},
		{name: "throttled", err: &ProtocolError{Status: http.StatusTooManyRequests}, retry: gen.RetryBackoff, ambig: true},
		{name: "server", err: &ProtocolError{Status: http.StatusBadGateway}, retry: gen.RetryBackoff, ambig: true},
		{name: "not found", err: &ProtocolError{Status: http.StatusNotFound, Code: "run_not_found"}, retry: gen.RetryNever, perm: true},
		{name: "lease", err: &ProtocolError{Status: http.StatusConflict, Code: "lease_expired"}, retry: gen.RetryAfterRefresh},
		{name: "reconcile", err: &ProtocolError{Status: http.StatusConflict, Code: "idempotency_conflict", Retry: gen.RetryReconcile}, retry: gen.RetryReconcile, perm: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var protocolErr *ProtocolError
			if !errors.As(tc.err, &protocolErr) {
				t.Fatal("case is not a ProtocolError")
			}
			if got := protocolErr.Disposition(); got != tc.retry {
				t.Fatalf("disposition = %s, want %s", got, tc.retry)
			}
			if got := IsPermanentRejection(tc.err); got != tc.perm {
				t.Fatalf("permanent = %v, want %v", got, tc.perm)
			}
			if got := IsAmbiguous(tc.err); got != tc.ambig {
				t.Fatalf("ambiguous = %v, want %v", got, tc.ambig)
			}
		})
	}
	if !IsPermanentRejection(&ProtocolError{Status: http.StatusForbidden, Code: "unauthorized_credential_class"}) {
		t.Fatal("wrong-instance 403 must stay permanent")
	}
	if IsPermanentRejection(&ProtocolError{Status: http.StatusForbidden, Code: "group_revalidation_required"}) {
		t.Fatal("refreshable 403 must not be permanent")
	}
	if IsPermanentRejection(&ProtocolError{Status: http.StatusForbidden, BodyReadErr: errors.New("truncated")}) {
		t.Fatal("unreadable 403 must not be permanent")
	}
}

func TestRawTransportsShareBoundsAndEncoding(t *testing.T) {
	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("fake control: %v", err)
	}
	defer fake.Close()
	fake.HandleJSON(http.MethodPost, "/api/v2/archive/ingest", "", http.StatusOK, map[string]any{"batch_id": "11111111-1111-4111-8111-111111111111"})
	fake.HandleJSON(http.MethodPost, "/mcp/symmetry", "", http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": 7, "result": map[string]any{}})

	client, err := New(fake.URL())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	gzipBody := []byte{0x1f, 0x8b, 0x08, 0x00}
	if body, err := client.ArchiveIngest(context.Background(), "sym_inst_x", gzipBody); err != nil || len(body) == 0 {
		t.Fatalf("archive ingest: %q %v", body, err)
	}
	mcpBody, err := client.MCPCall(context.Background(), "sym_recall_x", "/mcp/symmetry", []byte(`{"jsonrpc":"2.0","id":7,"method":"ping"}`))
	if err != nil || len(mcpBody) == 0 {
		t.Fatalf("mcp call: %q %v", mcpBody, err)
	}
	if violations := fake.Violations(); len(violations) != 0 {
		t.Fatalf("contract violations: %v", violations)
	}
	requests := fake.Requests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d", len(requests))
	}
	if requests[0].Header.Get("content-encoding") != "gzip" {
		t.Fatalf("ingest encoding = %q", requests[0].Header.Get("content-encoding"))
	}
	if requests[1].Header.Get("authorization") != "Bearer sym_recall_x" {
		t.Fatalf("mcp authorization = %q", requests[1].Header.Get("authorization"))
	}
}
