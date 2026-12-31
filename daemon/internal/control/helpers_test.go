package control_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

var ctx = context.Background()

const (
	instanceToken = "instance-token"
	runID         = "0193ad10-0000-7000-8000-000000000002"
	claimID       = "0193ad10-0000-7000-8000-000000000003"
	commandID     = "0193ad10-0000-7000-8000-000000000004"
	switchID      = "0193ad10-0000-7000-8000-000000000005"
	instanceID    = "0193ad10-0000-7000-8000-000000000001"
	localID       = "1111111111111111111111111111111111111111111111111111111111111111"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func clientOver(t testing.TB, transport roundTrip) *control.Client {
	t.Helper()
	client, err := control.NewWithHTTPClient("http://127.0.0.1:1", &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// answering replies to every request with status and body, without a server.
func answering(t testing.TB, status int, body io.Reader) *control.Client {
	t.Helper()
	return clientOver(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
	})
}

func replying(t testing.TB, status int, body string) *control.Client {
	t.Helper()
	return answering(t, status, strings.NewReader(body))
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
