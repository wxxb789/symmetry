package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewRejectsPlaintextRemoteControl(t *testing.T) {
	if _, err := New("http://control.example.com"); err == nil {
		t.Fatal("expected plaintext remote control rejection")
	}
	if _, err := New("ftp://127.0.0.1"); err == nil {
		t.Fatal("expected unsupported scheme rejection")
	}
	if _, err := New("http://127.0.0.1:4000"); err != nil {
		t.Fatalf("loopback control rejected: %v", err)
	}
	if _, err := New("https://control.example.com"); err != nil {
		t.Fatalf("https control rejected: %v", err)
	}
}

func TestEnrollSendsContractAndReadsToken(t *testing.T) {
	var seen map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v2/instances/enroll" {
			t.Errorf("unexpected path %s", request.URL.Path)
		}
		if request.Header.Get("content-type") != "application/json" {
			t.Errorf("unexpected content type %s", request.Header.Get("content-type"))
		}
		if request.Header.Get("x-symmetry-protocol-version") != "2.0.0" {
			t.Errorf("missing protocol version handshake: %q", request.Header.Get("x-symmetry-protocol-version"))
		}
		if err := json.NewDecoder(request.Body).Decode(&seen); err != nil {
			t.Errorf("decode request: %v", err)
		}
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{
			"schema_version": "symmetry.v2.enroll_response",
			"instance_id": "0193ac10-1234-7abc-8def-0123456789ab",
			"instance_token": "sym_inst_abcdefghijklmnopqrstuvwxyz012345",
			"token_expires_at": "2027-03-09T14:06:02Z"
		}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	result, err := client.Enroll(context.Background(), "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", EnrollAttrs{
		InstanceKind:       "member",
		Hostname:           "eng-ws",
		OS:                 "windows",
		Arch:               "amd64",
		MachineFingerprint: "machine:abcdef012345",
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if result.InstanceToken == "" || result.InstanceID == "" {
		t.Fatalf("missing enrollment result: %+v", result)
	}
	if seen["schema_version"] != "symmetry.v2.enroll_request" || seen["access_token"] != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("unexpected request body: %+v", seen)
	}
	if seen["machine_fingerprint"] != "machine:abcdef012345" {
		t.Fatalf("unexpected fingerprint: %+v", seen)
	}
}

func TestEnrollSurfacesProtocolErrorCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = writer.Write([]byte(`{"error":"invalid_enrollment_token_class","code":"audience_mismatch"}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	_, err = client.Enroll(context.Background(), "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", EnrollAttrs{
		InstanceKind:       "member",
		Hostname:           "eng-ws",
		OS:                 "windows",
		Arch:               "amd64",
		MachineFingerprint: "machine:abcdef012345",
	})
	var apiError *APIError
	if !errors.As(err, &apiError) {
		t.Fatalf("expected APIError, got %v", err)
	}
	if apiError.Status != http.StatusUnauthorized || apiError.Code != "audience_mismatch" {
		t.Fatalf("unexpected error %+v", apiError)
	}
}

func TestAuthConfigReadsEntraSettings(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{
			"schema_version": "symmetry.v2.auth_config",
			"authority_url": "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0",
			"client_id": "11111111-2222-3333-4444-555555555555",
			"tenant_id": "11111111-2222-3333-4444-555555555555",
			"browser_scopes": ["openid"],
			"enroll_scope": "api://11111111-2222-3333-4444-555555555555/Instance.Enroll"
		}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	config, err := client.AuthConfig(context.Background())
	if err != nil {
		t.Fatalf("auth config: %v", err)
	}
	if config.ClientID == "" || config.EnrollScope == "" {
		t.Fatalf("missing auth config values: %+v", config)
	}
}

func TestAuthConfigScansAndValidatesTheResponse(t *testing.T) {
	const valid = `{
		"schema_version": "symmetry.v2.auth_config",
		"authority_url": "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0",
		"client_id": "11111111-2222-3333-4444-555555555555",
		"tenant_id": "11111111-2222-3333-4444-555555555555",
		"browser_scopes": ["openid"],
		"enroll_scope": "api://11111111-2222-3333-4444-555555555555/Instance.Enroll"
	}`

	cases := map[string]struct {
		body string
		want string
	}{
		"trailing data":  {body: valid + ` {"extra":true}`, want: "trailing_data"},
		"duplicate keys": {body: `{"schema_version":"symmetry.v2.auth_config","schema_version":"x"}`, want: "duplicate_key"},
		"schema drift":   {body: `{"schema_version":"symmetry.v2.auth_config"}`, want: "validate auth-config"},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("content-type", "application/json")
				_, _ = writer.Write([]byte(testCase.body))
			}))
			defer server.Close()

			client, err := New(server.URL)
			if err != nil {
				t.Fatalf("client: %v", err)
			}

			_, err = client.AuthConfig(context.Background())
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("expected %q rejection, got %v", testCase.want, err)
			}
		})
	}
}

func TestSubmitTerminalAndReceiptValidateStrictDraft7Schemas(t *testing.T) {
	const runID = "0193ad09-1234-7abc-8def-0123456789ab"
	const transitionID = "terminal-one"

	badCases := map[string]string{
		"missing replayed": `{"run_id":"` + runID + `","transition_id":"` + transitionID + `","state":"succeeded","outcome":"accepted"}`,
		"null replayed":    `{"run_id":"` + runID + `","transition_id":"` + transitionID + `","state":"succeeded","replayed":null,"outcome":"accepted"}`,
		"unknown field":    `{"run_id":"` + runID + `","transition_id":"` + transitionID + `","state":"succeeded","replayed":false,"outcome":"accepted","extra":true}`,
	}

	for name, respBody := range badCases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("content-type", "application/json")
				_, _ = w.Write([]byte(respBody))
			}))
			defer server.Close()

			client, err := New(server.URL)
			if err != nil {
				t.Fatalf("client: %v", err)
			}
			if _, err := client.SubmitTerminal(context.Background(), "sym_inst_x", runID, transitionID, []byte(`{}`)); err == nil {
				t.Fatalf("%s: expected strict Draft 7 rejection", name)
			}
		})
	}

	// Valid stop_proof and external_effect receipt delivery + ReEnroll endpoint.
	var paths []string
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v2/receipts/stop-proof/"):
			_, _ = w.Write([]byte(`{"kind":"stop_proof","id":"switch-1","replayed":false,"outcome":"accepted"}`))
		case strings.HasPrefix(r.URL.Path, "/api/v2/receipts/effects/"):
			_, _ = w.Write([]byte(`{"kind":"external_effect","id":"action-1","replayed":true,"outcome":"replayed"}`))
		case strings.HasPrefix(r.URL.Path, "/api/v2/instances/") && strings.HasSuffix(r.URL.Path, "/re-enroll"):
			_, _ = w.Write([]byte(`{"schema_version":"symmetry.v2.enroll_response","instance_id":"0193ac10-1234-7abc-8def-0123456789ab","instance_token":"sym_inst_re_enrolled_token_0123456789abcdef","token_expires_at":"2027-03-09T14:06:02Z"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer okServer.Close()

	client, err := New(okServer.URL)
	if err != nil {
		t.Fatalf("ok client: %v", err)
	}
	ack1, err := client.SubmitReceipt(context.Background(), "sym_inst_x", "stop_proof", "switch-1", []byte(`{"schema_version":"symmetry.v2.gdd_stage_receipt","task_id":"0193ad10-0000-7000-8000-000000000001","stage":"implement","subject_commit_oid":"0123456789abcdef0123456789abcdef01234567","state":"succeeded","action_key":"gdd:stage:implement:abcd1234"}`))
	if err != nil || ack1.Replayed {
		t.Fatalf("submit stop_proof: %+v %v", ack1, err)
	}
	ack2, err := client.SubmitReceipt(context.Background(), "sym_inst_x", "external_effect", "action-1", []byte(`{"schema_version":"symmetry.v2.gdd_publication_result","action_key":"gdd:stage:publish:abcd1234","task_id":"0193ad10-0000-7000-8000-000000000001","stage":"publish","subject_commit_oid":"0123456789abcdef0123456789abcdef01234567","state":"succeeded","remote_receipt":{"provider":"github","outcome":"created"}}`))
	if err != nil || !ack2.Replayed {
		t.Fatalf("submit external_effect: %+v %v", ack2, err)
	}
	reEnrolled, err := client.ReEnroll(context.Background(), "0193ac10-1234-7abc-8def-0123456789ab", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", EnrollAttrs{
		InstanceKind:       "member",
		Hostname:           "eng-ws",
		OS:                 "windows",
		Arch:               "amd64",
		MachineFingerprint: "machine:abcdef012345",
	})
	if err != nil || !strings.HasPrefix(reEnrolled.InstanceToken, "sym_inst_") {
		t.Fatalf("re-enroll: %+v %v", reEnrolled, err)
	}
	if len(paths) != 3 {
		t.Fatalf("unexpected paths: %v", paths)
	}
}

func TestSubmitTerminalReplaysExactBytes(t *testing.T) {
	const runID = "0193ac11-1234-7abc-8def-0123456789ab"
	const body = "{\"schema_version\":\"symmetry.v2.terminal_transition\",\"claim_id\":\"0193ac10-aaaa-7abc-8def-0123456789ab\",\"generation\":1,\"runtime_epoch\":1,\"state\":\"succeeded\",\"transition_id\":\"terminal-1\"}"

	var seen []byte
	var method, path, authorization, idempotency string

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		method = request.Method
		path = request.URL.Path
		authorization = request.Header.Get("authorization")
		idempotency = request.Header.Get("idempotency-key")
		seen, _ = io.ReadAll(request.Body)

		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"run_id":"` + runID + `","transition_id":"terminal-1","state":"succeeded","replayed":true,"outcome":"replayed"}`))
	}))
	defer server.Close()

	client, err := New(server.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	receipt, err := client.SubmitTerminal(context.Background(), "sym_inst_token", runID, "terminal-1", []byte(body))
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if method != http.MethodPut || path != "/api/v2/runs/"+runID+"/terminal/terminal-1" {
		t.Fatalf("unexpected request %s %s", method, path)
	}
	if authorization != "Bearer sym_inst_token" || idempotency != "terminal-1" {
		t.Fatalf("unexpected headers auth=%q idempotency=%q", authorization, idempotency)
	}
	if string(seen) != body {
		t.Fatalf("terminal body changed: %q", seen)
	}
	if !receipt.Replayed {
		t.Fatalf("expected the replayed flag: %+v", receipt)
	}
}

func TestDoJSONClassifiesUnreadableResponseBodiesByOutcome(t *testing.T) {
	t.Run("4xx_truncated_preserves_status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "128")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"group`))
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
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError on truncated 403, got %v", err)
		}
		if apiErr.Status != http.StatusForbidden || apiErr.Code != "" || apiErr.BodyReadErr == nil {
			t.Fatalf("unexpected APIError: %#v", apiErr)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected wrapped io.ErrUnexpectedEOF, got %v", err)
		}
	})

	t.Run("4xx_oversized_preserves_status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(strings.Repeat("x", maxResponseBytes+16)))
		}))
		defer server.Close()

		client, err := New(server.URL)
		if err != nil {
			t.Fatalf("client: %v", err)
		}
		_, err = client.AuthConfig(context.Background())
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *APIError on oversized 400, got %v", err)
		}
		if apiErr.Status != http.StatusBadRequest || apiErr.Code != "" || apiErr.BodyReadErr == nil {
			t.Fatalf("unexpected APIError: %#v", apiErr)
		}
	})

	t.Run("2xx_truncated_is_ambiguous", func(t *testing.T) {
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
		if err == nil {
			t.Fatal("expected error on truncated 200")
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("truncated 200 must return *APIError, got %v", err)
		}
		if apiErr.Status != http.StatusOK || !apiErr.AmbiguousResponse || apiErr.BodyReadErr == nil {
			t.Fatalf("unexpected APIError: %#v", apiErr)
		}
		if !IsAmbiguous(err) || IsPermanentRejection(err) {
			t.Fatalf("truncated 200 classification: ambiguous=%v permanent=%v", IsAmbiguous(err), IsPermanentRejection(err))
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected wrapped io.ErrUnexpectedEOF, got %v", err)
		}
	})
}
