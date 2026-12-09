package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	result, err := client.Enroll(context.Background(), "access-token", EnrollAttrs{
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
	if seen["schema_version"] != "symmetry.v2.enroll_request" || seen["access_token"] != "access-token" {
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

	_, err = client.Enroll(context.Background(), "token", EnrollAttrs{InstanceKind: "member"})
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
