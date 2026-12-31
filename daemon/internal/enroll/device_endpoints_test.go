package enroll_test

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/enroll"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestEndpointsDeriveFromTheAdvertisedV2Authority(t *testing.T) {
	t.Parallel()
	const tenant = "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555"
	for _, authority := range []string{tenant + "/v2.0", tenant + "/v2.0/", tenant} {
		t.Run(authority, func(t *testing.T) {
			t.Parallel()
			var requested []string
			client := &enroll.DeviceClient{
				AuthorityURL: authority,
				Sleep:        noSleep,
				HTTP: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					requested = append(requested, request.URL.String())
					return jsonResponse(http.StatusOK, `{"device_code":"d","expires_in":30,"access_token":"delegated"}`), nil
				})},
			}
			code, err := client.RequestDeviceCode(context.Background())
			if err != nil {
				t.Fatalf("RequestDeviceCode: %v", err)
			}
			if _, err := client.PollAccessToken(context.Background(), code); err != nil {
				t.Fatalf("PollAccessToken: %v", err)
			}
			want := []string{tenant + "/oauth2/v2.0/devicecode", tenant + "/oauth2/v2.0/token"}
			if !slices.Equal(requested, want) {
				t.Fatalf("requested %v, want %v", requested, want)
			}
		})
	}
}

func TestAuthorityMustBeHTTPSOutsideLoopback(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"https://login.example.com":   true,
		"http://127.0.0.1:4000":       true,
		"http://[::1]:4000":           true,
		"http://localhost:4000":       true,
		"http://login.example.com":    false,
		"http://10.0.0.1":             false,
		"ftp://login.example.com":     false,
		"login.example.com/no-scheme": false,
	}
	for authority, allowed := range cases {
		var sent bool
		client := &enroll.DeviceClient{
			AuthorityURL: authority,
			HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sent = true
				return jsonResponse(http.StatusOK, `{}`), nil
			})},
		}
		_, err := client.RequestDeviceCode(context.Background())
		if sent != allowed || (err == nil) != allowed {
			t.Errorf("%s: sent=%v err=%v, want allowed=%v", authority, sent, err, allowed)
		}
	}
}
