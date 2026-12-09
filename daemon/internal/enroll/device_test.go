package enroll

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

type stubDevice struct {
	code        *DeviceCode
	accessToken string
	requests    int
}

func (s *stubDevice) RequestDeviceCode(context.Context) (*DeviceCode, error) {
	s.requests++
	return s.code, nil
}

func (s *stubDevice) PollAccessToken(context.Context, *DeviceCode) (string, error) {
	return s.accessToken, nil
}

func TestFlowEnrollsAndPersists(t *testing.T) {
	var saved *control.EnrollResult
	device := &stubDevice{
		code: &DeviceCode{
			DeviceCode:      "device-code",
			UserCode:        "ABCD-EFGH",
			VerificationURI: "https://microsoft.com/devicelogin",
		},
		accessToken: "delegated-access-token",
	}

	var output bytes.Buffer
	flow := &Flow{
		Device: device,
		Enroll: func(_ context.Context, accessToken string) (*control.EnrollResult, error) {
			if accessToken != "delegated-access-token" {
				t.Fatalf("unexpected access token %q", accessToken)
			}
			return &control.EnrollResult{
				InstanceID:     "0193ac10-1234-7abc-8def-0123456789ab",
				InstanceToken:  "sym_inst_abcdefghijklmnopqrstuvwxyz012345",
				TokenExpiresAt: time.Date(2027, 3, 9, 14, 6, 2, 0, time.UTC),
			}, nil
		},
		Save: func(_ context.Context, result *control.EnrollResult) error {
			saved = result
			return nil
		},
		Out: &output,
	}

	if err := flow.Run(context.Background()); err != nil {
		t.Fatalf("flow: %v", err)
	}
	if saved == nil || saved.InstanceToken == "" {
		t.Fatal("enrollment was not persisted")
	}
	if !strings.Contains(output.String(), "ABCD-EFGH") || !strings.Contains(output.String(), "Enrolled instance") {
		t.Fatalf("unexpected operator output %q", output.String())
	}
}

func TestDeviceClientRedeemsDelegatedAccessToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		switch request.URL.Path {
		case "/oauth2/v2.0/devicecode":
			_ = request.ParseForm()
			if request.Form.Get("client_id") != "client-id" || request.Form.Get("scope") != "api://client-id/Instance.Enroll" {
				t.Errorf("unexpected device form %v", request.Form)
			}
			_, _ = writer.Write([]byte(`{
				"device_code": "device-code",
				"user_code": "ABCD-EFGH",
				"verification_uri": "https://microsoft.com/devicelogin",
				"expires_in": 30,
				"interval": 0
			}`))
		case "/oauth2/v2.0/token":
			_ = request.ParseForm()
			if request.Form.Get("device_code") != "device-code" {
				t.Errorf("unexpected token form %v", request.Form)
			}
			_, _ = writer.Write([]byte(`{"access_token":"delegated-access-token","token_type":"Bearer"}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := &DeviceClient{
		AuthorityURL: server.URL,
		ClientID:     "client-id",
		Scope:        "api://client-id/Instance.Enroll",
	}

	code, err := client.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("request code: %v", err)
	}
	token, err := client.PollAccessToken(context.Background(), code)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if token != "delegated-access-token" {
		t.Fatalf("unexpected token %q", token)
	}
}

func TestDeviceClientRejectsDeclinedAuthorization(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		if request.URL.Path == "/oauth2/v2.0/token" {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":"authorization_declined"}`))
			return
		}
		_, _ = writer.Write([]byte(`{"device_code":"d","user_code":"u","verification_uri":"https://example.com","expires_in":30,"interval":0}`))
	}))
	defer server.Close()

	client := &DeviceClient{AuthorityURL: server.URL, ClientID: "client-id", Scope: "scope"}
	code, err := client.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("request code: %v", err)
	}
	if _, err := client.PollAccessToken(context.Background(), code); err == nil {
		t.Fatal("expected declined authorization error")
	}
}

func TestDeviceClientRequiresHTTPSOutsideLoopback(t *testing.T) {
	client := &DeviceClient{AuthorityURL: "http://login.example.com", ClientID: "client-id"}
	if _, err := client.RequestDeviceCode(context.Background()); err == nil {
		t.Fatal("expected insecure authority rejection")
	}
}
