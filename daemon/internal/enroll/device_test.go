package enroll

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	var requestedURLs []string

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
			_, _ = writer.Write([]byte(`{"device_code":"d","user_code":"u","verification_uri":"https://example.com","expires_in":30,"interval":1}`))
		case "/" + tenant + "/oauth2/v2.0/token":
			_, _ = writer.Write([]byte(`{"access_token":"delegated"}`))
		default:
			t.Errorf("unexpected path %s", request.URL.Path)
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	client, err := control.New(server.URL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}

	config, err := client.AuthConfig(context.Background())
	if err != nil {
		t.Fatalf("auth config: %v", err)
	}
	expectedAuthority := "https://login.microsoftonline.com/" + tenant + "/v2.0"
	if config.AuthorityURL != expectedAuthority {
		t.Fatalf("expected the advertised v2 issuer %q, got %q", expectedAuthority, config.AuthorityURL)
	}

	// Pass config.AuthorityURL unchanged and intercept only the transport connection to
	// prove the exact full HTTPS URLs requested by DeviceClient.
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestedURLs = append(requestedURLs, req.URL.String())
		cloned := req.Clone(req.Context())
		cloned.URL.Scheme = serverURL.Scheme
		cloned.URL.Host = serverURL.Host
		cloned.Host = serverURL.Host
		return server.Client().Transport.RoundTrip(cloned)
	})

	device := &DeviceClient{
		HTTP:         &http.Client{Transport: transport},
		AuthorityURL: config.AuthorityURL,
		ClientID:     config.ClientID,
		Scope:        config.EnrollScope,
		Sleep:        func(context.Context, time.Duration) error { return nil },
	}

	code, err := device.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("request code: %v", err)
	}
	if _, err := device.PollAccessToken(context.Background(), code); err != nil {
		t.Fatalf("poll: %v", err)
	}

	wantDevice := fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/devicecode", tenant)
	wantToken := fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", tenant)
	if len(requestedURLs) != 2 || requestedURLs[0] != wantDevice || requestedURLs[1] != wantToken {
		t.Fatalf("unexpected requested URLs: got %v, want [%s %s]", requestedURLs, wantDevice, wantToken)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDevicePollingTransientFailureDoesNotUndercutLongFloorAndHonorsHTTPDateRetryAfter(t *testing.T) {
	var calls int32
	baseNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: baseNow}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("content-type", "application/json")
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			// 429 transient error after a 40s advertised interval: must NOT drop to 30s cap.
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = writer.Write([]byte(`{"error":"temporarily_unavailable"}`))
		case 2:
			// HTTP-date Retry-After 55s from current fake clock time.
			writer.Header().Set("retry-after", clock.Now().Add(55*time.Second).UTC().Format(http.TimeFormat))
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(`{"error":"authorization_pending"}`))
		default:
			_, _ = writer.Write([]byte(`{"access_token":"delegated"}`))
		}
	}))
	defer server.Close()

	device := &DeviceClient{AuthorityURL: server.URL, ClientID: "c", Now: clock.Now, Sleep: clock.Sleep}
	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 3600, Interval: 40}

	token, err := device.PollAccessToken(context.Background(), code)
	if err != nil || token != "delegated" {
		t.Fatalf("poll: token=%q err=%v", token, err)
	}
	if len(clock.recorded) != 3 {
		t.Fatalf("expected 3 waits, got %v", clock.recorded)
	}
	if clock.recorded[0] != 40*time.Second {
		t.Fatalf("initial wait mismatch: %v", clock.recorded)
	}
	if clock.recorded[1] < 40*time.Second {
		t.Fatalf("transient backoff undercut 40s floor: %v", clock.recorded)
	}
	if clock.recorded[2] != 55*time.Second {
		t.Fatalf("HTTP-date Retry-After not honored: %v", clock.recorded)
	}
}

func TestDevicePollingBacksOffImmediatelyOnDefaultFiveSecondTimeout(t *testing.T) {
	var calls int32
	baseNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: baseNow}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"after-timeouts"}`))
	}))
	defer server.Close()

	timeoutTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if atomic.AddInt32(&calls, 1) <= 3 {
			return nil, fmt.Errorf("simulated network timeout")
		}
		return server.Client().Transport.RoundTrip(req)
	})

	device := &DeviceClient{
		HTTP:         &http.Client{Transport: timeoutTransport},
		AuthorityURL: server.URL,
		ClientID:     "c",
		Now:          clock.Now,
		Sleep:        clock.Sleep,
	}
	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 300, Interval: 5}

	token, err := device.PollAccessToken(context.Background(), code)
	if err != nil || token != "after-timeouts" {
		t.Fatalf("poll: token=%q err=%v", token, err)
	}
	// Expected waits: initial 5s, then 10s, 20s, 30s (capped), strictly increasing above 5s floor.
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}
	if len(clock.recorded) != len(want) {
		t.Fatalf("expected waits %v, got %v", want, clock.recorded)
	}
	for i := range want {
		if clock.recorded[i] != want[i] {
			t.Fatalf("wait[%d] = %v, want %v (all=%v)", i, clock.recorded[i], want[i], clock.recorded)
		}
	}
}

func TestDevicePollingTimeoutAfterAboveCapRetryAfterNeverAccelerates(t *testing.T) {
	var calls int32
	baseNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: baseNow}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch atomic.LoadInt32(&calls) {
		case 1:
			// Pending with Retry-After: 55s while advertised floor is 5s.
			w.Header().Set("retry-after", "55")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
		default:
			_, _ = w.Write([]byte(`{"access_token":"after-retry-after-timeout"}`))
		}
	}))
	defer server.Close()

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if atomic.AddInt32(&calls, 1) == 2 {
			return nil, fmt.Errorf("simulated connection timeout after Retry-After 55s")
		}
		return server.Client().Transport.RoundTrip(req)
	})

	device := &DeviceClient{
		HTTP:         &http.Client{Transport: transport},
		AuthorityURL: server.URL,
		ClientID:     "c",
		Now:          clock.Now,
		Sleep:        clock.Sleep,
	}
	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 600, Interval: 5}

	token, err := device.PollAccessToken(context.Background(), code)
	if err != nil || token != "after-retry-after-timeout" {
		t.Fatalf("poll: token=%q err=%v", token, err)
	}
	if len(clock.recorded) != 3 {
		t.Fatalf("expected 3 waits, got %v", clock.recorded)
	}
	if clock.recorded[0] != 5*time.Second || clock.recorded[1] != 55*time.Second {
		t.Fatalf("expected [5s, 55s, ...], got %v", clock.recorded)
	}
	if clock.recorded[2] <= 55*time.Second {
		t.Fatalf("timeout after Retry-After: 55s accelerated polling to %v (all=%v)", clock.recorded[2], clock.recorded)
	}
}

func TestDevicePollingRejectsLateSuccessAfterDeadline(t *testing.T) {
	baseNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: baseNow}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		// Advance clock past the device deadline while the HTTP request is in flight.
		clock.now = clock.now.Add(10 * time.Second)
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"access_token":"late-token"}`))
	}))
	defer server.Close()

	device := &DeviceClient{AuthorityURL: server.URL, ClientID: "c", Now: clock.Now, Sleep: clock.Sleep}
	code := &DeviceCode{DeviceCode: "device-code", ExpiresIn: 5, Interval: 1}

	if _, err := device.PollAccessToken(context.Background(), code); err == nil {
		t.Fatal("expected deadline expiry on late in-flight response")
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
