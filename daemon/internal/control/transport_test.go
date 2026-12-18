package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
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
	fake.HandleJSON(http.MethodPost, "/api/v2/runs/0193ad11-0000-7000-8000-000000000011/turns", "start-turn-request", http.StatusOK, map[string]any{
		"replayed":            false,
		"run_id":              "0193ad11-0000-7000-8000-000000000011",
		"turn_id":             "turn-1",
		"observed_room_seq":   0,
		"room_seq":            0,
		"state_version":       0,
		"redaction_version":   0,
		"canonical_seed_json": "{}",
		"seed_sha256":         "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
	})
	fake.HandleJSON(http.MethodPut, "/api/v2/runs/0193ad11-0000-7000-8000-000000000011/steer/0193ad11-0000-7000-8000-000000000022/unapplied", "steer-unapplied-request", http.StatusOK, map[string]any{
		"replayed":      false,
		"outcome":       "not_applied_proven",
		"disposition":   "wake",
		"command_state": "rejected",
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
	if _, err := client.SteerUnapplied(context.Background(), "run-token", "0193ad11-0000-7000-8000-000000000011", "0193ad11-0000-7000-8000-000000000022", SteerUnappliedRequest{
		TurnID:       "turn-1",
		Status:       "not_applied_proven",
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
		{name: "wrong-instance 403", err: &ProtocolError{Status: http.StatusForbidden, Code: "unauthorized_credential_class"}, retry: gen.RetryNever, perm: true},
		{name: "refreshable 403", err: &ProtocolError{Status: http.StatusForbidden, Code: "group_revalidation_required"}, retry: gen.RetryNever},
		{name: "unreadable 403", err: &ProtocolError{Status: http.StatusForbidden, BodyReadErr: errors.New("truncated")}, retry: gen.RetryNever},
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

// A scrubbing boundary must never redact the enrollment access token: that
// token is the credential the request carries, not emitted content.
func TestScrubbingBoundaryPreservesEnrollmentCredential(t *testing.T) {
	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("fake control: %v", err)
	}
	defer fake.Close()
	response := map[string]any{
		"schema_version":   "symmetry.v2.enroll_response",
		"instance_id":      "0193ac10-1234-7abc-8def-0123456789ab",
		"instance_token":   "sym_inst_abcdefghijklmnopqrstuvwxyz012345",
		"token_expires_at": "2027-03-09T14:06:02Z",
	}
	fake.HandleJSON(http.MethodPost, "/api/v2/instances/enroll", "enroll-request", http.StatusOK, response)
	fake.HandleJSON(http.MethodPost, "/api/v2/instances/0193ac10-1234-7abc-8def-0123456789ab/re-enroll", "enroll-request", http.StatusOK, response)

	client, err := New(fake.URL())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.SetScrubber(envelopeScrubber(t, "canaryEnrollmentSecret0123456789"))

	accessToken := strings.Repeat("A", 64)
	attrs := EnrollAttrs{
		InstanceKind:       "member",
		Hostname:           "eng-ws",
		OS:                 "windows",
		Arch:               "amd64",
		MachineFingerprint: "machine:abcdef012345",
	}
	if _, err := client.Enroll(context.Background(), accessToken, attrs); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if _, err := client.ReEnroll(context.Background(), "0193ac10-1234-7abc-8def-0123456789ab", accessToken, attrs); err != nil {
		t.Fatalf("re-enroll: %v", err)
	}
	if violations := fake.Violations(); len(violations) != 0 {
		t.Fatalf("contract violations: %v", violations)
	}
	requests := fake.Requests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	for _, request := range requests {
		var body map[string]any
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Fatalf("decode %s body: %v", request.Path, err)
		}
		if body["access_token"] != accessToken {
			t.Fatalf("%s access_token was redacted at the seam: %+v", request.Path, body)
		}
	}
}

// Content-bearing []byte methods must scrub at the transport seam so a caller
// cannot emit raw secrets through internal/control.
func TestScrubbingBoundaryAppliesToContentBearingBodies(t *testing.T) {
	const secret = "canaryContentSecret0123456789ABCDEF"
	taskID := "0193ad11-0000-7000-8000-000000000044"
	path := "/api/v2/tasks/" + taskID + "/diff"

	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("fake control: %v", err)
	}
	defer fake.Close()
	fake.HandleJSON(http.MethodPut, path, "diff-projection-request", http.StatusOK, map[string]any{
		"task_id": taskID,
		"diff": map[string]any{
			"branch":        "main",
			"head":          "0123456789012345678901234567890123456789",
			"dirty":         false,
			"changed_paths": 0,
		},
	})

	client, err := New(fake.URL())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.SetScrubber(envelopeScrubber(t, secret))

	body := []byte(`{"claim_id":"0193ad11-0000-7000-8000-000000000033","generation":1,"runtime_epoch":0,"run_id":"0193ad11-0000-7000-8000-000000000011","local_worktree_id":"wt-1","launch_id":"launch-1","receipt_id":"receipt-1","branch":"main","head":"0123456789012345678901234567890123456789","dirty":true,"changed_paths":1,"diff_stat":"+` + secret + `"}`)
	if err := client.UpdateDiffProjection(context.Background(), "sym_inst_token", taskID, body); err != nil {
		t.Fatalf("diff projection: %v", err)
	}
	if violations := fake.Violations(); len(violations) != 0 {
		t.Fatalf("contract violations: %v", violations)
	}
	requests := fake.Requests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if bytes.Contains(requests[0].Body, []byte(secret)) {
		t.Fatalf("content-bearing body reached the wire unscrubbed: %s", requests[0].Body)
	}
	if !bytes.Contains(requests[0].Body, []byte("[REDACTED")) {
		t.Fatalf("scrub placeholder missing from the wire body: %s", requests[0].Body)
	}

	client.SetScrubber(func([]byte) ([]byte, error) { return nil, errors.New("scrub failed") })
	if err := client.UpdateDiffProjection(context.Background(), "sym_inst_token", taskID, body); err == nil {
		t.Fatal("expected a fail-closed scrub error")
	}
	if len(fake.Requests()) != 1 {
		t.Fatal("a body reached the wire after the seam scrubber failed")
	}
}

func envelopeScrubber(t *testing.T, credential string) func([]byte) ([]byte, error) {
	t.Helper()
	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		t.Fatal("egress boundary is required")
	}
	if err := boundary.Register([]string{credential}); err != nil {
		t.Fatalf("register credential: %v", err)
	}
	return func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.Envelope(raw)
		return scrubbed, err
	}
}

func TestProtocolErrorRetryPolicyIgnoresCorruptWireDispositions(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		retry gen.RetryDisposition
		perm  bool
		ambig bool
	}{
		{name: "too early", err: &ProtocolError{Status: http.StatusTooEarly}, retry: gen.RetryBackoff, ambig: true},
		{name: "corrupt wire retry", err: &ProtocolError{Status: http.StatusConflict, Retry: gen.RetryDisposition("bogus")}, retry: gen.RetryNever, perm: true},
		{name: "catalog beats wire retry", err: &ProtocolError{Status: http.StatusConflict, Code: "idempotency_conflict", Retry: gen.RetryBackoff}, retry: gen.RetryReconcile, perm: true},
		{name: "wire retry beats status", err: &ProtocolError{Status: http.StatusConflict, Retry: gen.RetryBackoff}, retry: gen.RetryBackoff},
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
}

func TestParseWireErrorDropsUnknownRetryDisposition(t *testing.T) {
	if got := parseWireError([]byte(`{"code":"run_not_found","retry":"bogus"}`)); got.Retry != "" {
		t.Fatalf("corrupt wire retry survived: %q", got.Retry)
	}
	if got := parseWireError([]byte(`{"code":"run_not_found","retry":"reconcile"}`)); got.Retry != gen.RetryReconcile {
		t.Fatalf("valid wire retry = %q, want %q", got.Retry, gen.RetryReconcile)
	}
}

func TestProtocolErrorReportsCodeAndDetailForMissingCredential(t *testing.T) {
	client, err := New("http://127.0.0.1:4000")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	err = client.UpdateDiffProjection(context.Background(), "", "0193ad11-0000-7000-8000-000000000044", []byte(`{}`))
	var protocolErr *ProtocolError
	if !errors.As(err, &protocolErr) {
		t.Fatalf("missing credential error = %v, want ProtocolError", err)
	}
	message := protocolErr.Error()
	if !strings.Contains(message, string(gen.ErrorUnauthorizedCredentialClass)) {
		t.Fatalf("error %q is missing the error code", message)
	}
	if !strings.Contains(message, "requires") {
		t.Fatalf("error %q is missing the detail", message)
	}
}

// A 2xx response Control already committed cannot be read or decoded leaves the
// mutation's outcome ambiguous, while a failure before the request reaches
// Control stays definitive.
func TestUnreadableSuccessResponsesAreAmbiguousButPreSendFailuresAreNot(t *testing.T) {
	t.Run("truncated_2xx_body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"schema_version":"sym`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer server.Close()

		client, err := New(server.URL)
		if err != nil {
			t.Fatalf("client: %v", err)
		}
		_, err = client.AuthConfig(context.Background())
		var protocolErr *ProtocolError
		if !errors.As(err, &protocolErr) {
			t.Fatalf("truncated 200 = %v, want *ProtocolError", err)
		}
		if protocolErr.Status != http.StatusOK || !protocolErr.AmbiguousResponse || protocolErr.BodyReadErr == nil {
			t.Fatalf("unexpected ProtocolError: %#v", protocolErr)
		}
		if !IsAmbiguous(err) {
			t.Fatalf("truncated 200 must be ambiguous: %v", err)
		}
		if IsPermanentRejection(err) {
			t.Fatalf("truncated 200 must not be a permanent rejection: %v", err)
		}
	})

	t.Run("malformed_2xx_json", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"schema_version":`))
		}))
		defer server.Close()

		client, err := New(server.URL)
		if err != nil {
			t.Fatalf("client: %v", err)
		}
		_, err = client.AuthConfig(context.Background())
		var protocolErr *ProtocolError
		if !errors.As(err, &protocolErr) {
			t.Fatalf("malformed 200 = %v, want *ProtocolError", err)
		}
		if protocolErr.Status != http.StatusOK || !protocolErr.AmbiguousResponse || protocolErr.Cause == nil {
			t.Fatalf("unexpected ProtocolError: %#v", protocolErr)
		}
		if !IsAmbiguous(err) {
			t.Fatalf("malformed 200 must be ambiguous: %v", err)
		}
		if IsPermanentRejection(err) {
			t.Fatalf("malformed 200 must not be a permanent rejection: %v", err)
		}
	})

	t.Run("missing_token", func(t *testing.T) {
		client, err := New("http://127.0.0.1:4000")
		if err != nil {
			t.Fatalf("client: %v", err)
		}
		err = client.UpdateDiffProjection(context.Background(), "", "0193ad11-0000-7000-8000-000000000044", []byte(`{}`))
		if err == nil {
			t.Fatal("expected a missing-token error")
		}
		if IsAmbiguous(err) {
			t.Fatalf("missing token must not be ambiguous: %v", err)
		}
	})

	t.Run("pre_send_validation", func(t *testing.T) {
		client, err := New("http://127.0.0.1:4000")
		if err != nil {
			t.Fatalf("client: %v", err)
		}
		_, err = client.StartTurnWithReceipt(context.Background(), "run-token", "0193ad11-0000-7000-8000-000000000011", StartTurnRequest{
			TurnID:     "turn-1",
			ClaimID:    "0193ad11-0000-7000-8000-000000000033",
			Generation: 1,
		})
		if err == nil {
			t.Fatal("expected a pre-send schema rejection")
		}
		if IsAmbiguous(err) {
			t.Fatalf("pre-send schema failure must not be ambiguous: %v", err)
		}
	})
}

func TestSteerHTTPReceiptsAreIdempotentWithInstanceToken(t *testing.T) {
	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("fake control: %v", err)
	}
	defer fake.Close()
	const (
		runID = "0193ad11-0000-7000-8000-000000000011"
		cmdB  = "0193ad11-0000-7000-8000-000000000022"
		cmdB2 = "0193ad11-0000-7000-8000-000000000023"
		cmdB3 = "0193ad11-0000-7000-8000-000000000024"
		claim = "0193ad11-0000-7000-8000-000000000033"
	)
	var appliedCalls atomic.Int32
	fake.Handle(http.MethodPut, "/api/v2/runs/"+runID+"/steer/"+cmdB+"/applied", "steer-applied-request", func(contractfake.Request) (int, []byte) {
		replayed := appliedCalls.Add(1) > 1
		raw, _ := json.Marshal(map[string]any{
			"replayed": replayed, "command_id": cmdB, "seq": 4, "advanced": true, "outcome": "applied",
		})
		return http.StatusOK, raw
	})
	fake.HandleJSON(http.MethodPut, "/api/v2/runs/"+runID+"/steer/"+cmdB2+"/unapplied", "steer-unapplied-request", http.StatusOK, map[string]any{
		"replayed": false, "outcome": "not_applied_proven", "disposition": "wake", "command_state": "rejected",
	})
	fake.HandleJSON(http.MethodPut, "/api/v2/runs/"+runID+"/steer/"+cmdB3+"/unapplied", "steer-unapplied-request", http.StatusOK, map[string]any{
		"replayed": true, "outcome": "unknown", "disposition": "steer_unknown", "command_state": "unknown",
	})

	client, err := New(fake.URL())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	ctx := context.Background()
	applied := SteerAppliedRequest{TurnID: "turn-1", CoveredRoomSeq: 9, RuntimeEpoch: 2, ClaimID: claim, Generation: 1}
	first, err := client.AckSteerApplied(ctx, "sym_inst_restart_token", runID, cmdB, applied)
	if err != nil || first.Replayed || first.Seq != 4 || first.Outcome != "applied" {
		t.Fatalf("first applied: receipt=%+v err=%v", first, err)
	}
	second, err := client.AckSteerApplied(ctx, "sym_inst_restart_token", runID, cmdB, applied)
	if err != nil || !second.Replayed || second.CommandID != cmdB {
		t.Fatalf("duplicate applied replay: receipt=%+v err=%v", second, err)
	}
	proven, err := client.SteerUnapplied(ctx, "sym_inst_restart_token", runID, cmdB2, SteerUnappliedRequest{
		TurnID: "turn-1", Status: "not_applied_proven", RuntimeEpoch: 2, ClaimID: claim, Generation: 1,
	})
	if err != nil || proven.Outcome != "not_applied_proven" || proven.Disposition != "wake" {
		t.Fatalf("not_applied_proven: receipt=%+v err=%v", proven, err)
	}
	unknown, err := client.SteerUnapplied(ctx, "sym_inst_restart_token", runID, cmdB3, SteerUnappliedRequest{
		TurnID: "turn-1", Status: "unknown", RuntimeEpoch: 2, ClaimID: claim, Generation: 1,
	})
	if err != nil || unknown.Outcome != "unknown" || unknown.Disposition != "steer_unknown" {
		t.Fatalf("unknown: receipt=%+v err=%v", unknown, err)
	}
	if violations := fake.Violations(); len(violations) != 0 {
		t.Fatalf("contract violations: %v", violations)
	}
	requests := fake.Requests()
	if len(requests) != 4 {
		t.Fatalf("requests = %d, want 4", len(requests))
	}
	for _, request := range requests {
		if request.Header.Get("authorization") != "Bearer sym_inst_restart_token" {
			t.Fatalf("steer replay token = %q", request.Header.Get("authorization"))
		}
		var body map[string]any
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Fatalf("decode steer request: %v", err)
		}
		if body["claim_id"] != claim || body["turn_id"] != "turn-1" || body["runtime_epoch"].(float64) != 2 {
			t.Fatalf("steer request missing fence/turn fields: %s", request.Body)
		}
	}
	if body := string(requests[0].Body); !strings.Contains(body, `"covered_room_seq":9`) {
		t.Fatalf("applied request missing covered_room_seq: %s", body)
	}
}
