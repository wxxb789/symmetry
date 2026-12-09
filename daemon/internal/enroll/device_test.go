package enroll

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

type fakeClock struct {
	now      time.Time
	recorded []time.Duration
	sleep    func(time.Duration)
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(_ context.Context, duration time.Duration) error {
	c.recorded = append(c.recorded, duration)
	if c.sleep != nil {
		c.sleep(duration)
	}
	c.now = c.now.Add(duration)
	return nil
}

func TestFlowEnrollsAndPersists(t *testing.T) {
	var saved *control.EnrollResult
	device := &stubDevice{
		code:        &DeviceCode{UserCode: "ABCD-EFGH", VerificationURI: "https://example.com"},
		accessToken: "delegated-access-token",
	}

	var output bytes.Buffer
	flow := &Flow{
		Device: device,
		Enroll: func(context.Context, string) (*control.EnrollResult, error) {
			return &control.EnrollResult{InstanceID: "instance-1", InstanceToken: "sym_inst_x", TokenExpiresAt: time.Now().UTC()}, nil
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

func TestDeviceClientResolvesEndpointsFromTheAdvertisedIssuer(t *testing.T) {
	const tenant = "11111111-2222-3333-4444-555555555555"
	var devicePath, tokenPath string

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")

		switch request.URL.Path {
		case "/api/v2/auth/config":
			_, _ = writer.Write([]byte(`{
				"schema_version": "symmetry.v2.auth_config",
				"authority_url": "https://login.microsoftonline.com/` + tenant + `/v2.0",
				"client_id": "` + tenant + `",
				"tenant_id": "` + tenant + `",
				"browser_scopes": ["openid"],
				"enroll_scope": "api://` + tenant + `/Instance.Enroll"
			}`))
		case "/" + tenant + "/oauth2/v2.0/devicecode":
			devicePath = request.URL.Path
			_, _ = writer.Write([]byte(`{"device_code":"d","user_code":"u","verification_uri":"https://example.com","expires_in":30,"interval":1}`))
		case "/" + tenant + "/oauth2/v2.0/token":
			tokenPath = request.URL.Path
			_, _ = writer.Write([]byte(`{"access_token":"delegated"}`))
		default:
			t.Errorf("unexpected path %s", request.URL.Path)
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}

	config, err := client.AuthConfig(context.Background())
	if err != nil {
		t.Fatalf("auth config: %v", err)
	}
	if !strings.HasSuffix(config.AuthorityURL, "/v2.0") {
		t.Fatalf("expected the advertised v2 issuer, got %q", config.AuthorityURL)
	}

	// The advertised authority carries the terminal /v2.0; the device endpoints must not
	// grow a second /v2.0 segment.
	device := &DeviceClient{
		AuthorityURL: server.URL + "/" + tenant + "/v2.0",
		ClientID:     config.ClientID,
		Scope:        config.EnrollScope,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	}

	code, err := device.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("request code: %v", err)
	}
	if devicePath != "/"+tenant+"/oauth2/v2.0/devicecode" {
		t.Fatalf("device endpoint mismatch: %q", devicePath)
	}

	if _, err := device.PollAccessToken(context.Background(), code); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if tokenPath != "/"+tenant+"/oauth2/v2.0/token" {
		t.Fatalf("token endpoint mismatch: %q", tokenPath)
	}
}

func TestDevicePollingHonorsInitialIntervalAndSlowDown(t *testing.T) {
	var calls int32
	responses := []string{
		`{"error":"slow_down"}`,
		`{"error":"slow_down"}`,
		`{"access_token":"delegated-access-token"}`,
	}
	statuses := []int{http.StatusBadRequest, http.StatusBadRequest, http.StatusOK}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		index := int(atomic.AddInt32(&calls, 1)) - 1
		if index >= len(responses) {
			index = len(responses) - 1
		}
		writer.WriteHeader(statuses[index])
		_, _ = writer.Write([]byte(responses[index]))
	}))
	defer server.Close()

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	device := &DeviceClient{AuthorityURL: server.URL, ClientID: "client-id", Now: clock.Now, Sleep: clock.Sleep}

	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 3600, Interval: 2}
	token, err := device.PollAccessToken(context.Background(), code)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if token != "delegated-access-token" {
		t.Fatalf("unexpected token %q", token)
	}
	if len(clock.recorded) < 3 {
		t.Fatalf("expected three waits, got %v", clock.recorded)
	}
	if clock.recorded[0] != 2*time.Second {
		t.Fatalf("expected the advertised initial interval first, waits=%v", clock.recorded)
	}
	if clock.recorded[1] <= clock.recorded[0] {
		t.Fatalf("slow_down must increase the delay, waits=%v", clock.recorded)
	}
	if clock.recorded[2] < clock.recorded[1] {
		t.Fatalf("slow_down must never lower the delay, waits=%v", clock.recorded)
	}
}

func TestDevicePollingNeverLowersServerDelay(t *testing.T) {
	var calls int32

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		index := int(atomic.AddInt32(&calls, 1))
		if index == 1 {
			writer.Header().Set("retry-after", "17")
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":"slow_down"}`))
			return
		}
		_, _ = writer.Write([]byte(`{"access_token":"delegated"}`))
	}))
	defer server.Close()

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	device := &DeviceClient{AuthorityURL: server.URL, ClientID: "c", Now: clock.Now, Sleep: clock.Sleep}

	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 3600, Interval: 2}
	if _, err := device.PollAccessToken(context.Background(), code); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(clock.recorded) < 2 {
		t.Fatalf("expected a follow-up wait, got %v", clock.recorded)
	}
	if clock.recorded[1] < 17*time.Second {
		t.Fatalf("server retry-after must not be lowered, waits=%v", clock.recorded)
	}
}

func TestDevicePollingExpiresAtTheDeviceDeadline(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&calls, 1)
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"error":"authorization_pending"}`))
	}))
	defer server.Close()

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	device := &DeviceClient{AuthorityURL: server.URL, ClientID: "c", Now: clock.Now, Sleep: clock.Sleep}

	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 1, Interval: 2}
	if _, err := device.PollAccessToken(context.Background(), code); err == nil {
		t.Fatal("expected device expiry")
	}
	if calls != 0 {
		t.Fatalf("no poll may start after the device deadline, saw %d", calls)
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

	client := &DeviceClient{AuthorityURL: server.URL, ClientID: "client-id", Scope: "scope", Sleep: func(context.Context, time.Duration) error { return nil }}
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
