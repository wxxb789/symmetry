package control_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
)

type class struct {
	disposition          gen.RetryDisposition
	permanent, ambiguous bool
}

func classOf(t *testing.T, err error) class {
	t.Helper()
	var failure *control.ProtocolError
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not a ProtocolError", err)
	}
	return class{failure.Disposition(), control.IsPermanentRejection(err), control.IsAmbiguous(err)}
}

func TestRejectionClassification(t *testing.T) {
	t.Parallel()
	wire := func(code, retry string) string { return `{"error":"` + code + `","retry":"` + retry + `"}` }
	never, refresh := gen.RetryNever, gen.RetryAfterRefresh
	backoff, reconcile := gen.RetryBackoff, gen.RetryReconcile
	cases := []struct {
		name   string
		status int
		body   string
		want   class
	}{
		{"catalog beats wire retry", 409, wire(string(gen.ErrorIdempotencyConflict), "backoff"), class{gen.ErrorRetry[gen.ErrorIdempotencyConflict], true, false}},
		{"wire retry beats status", 400, wire("unlisted", "backoff"), class{backoff, false, false}},
		{"wire reconcile is permanent", 409, wire("unlisted", "reconcile"), class{reconcile, true, false}},
		{"wire retry never beats status", 503, wire("unlisted", "never"), class{never, false, true}},
		{"unknown wire retry is dropped", 400, wire("unlisted", "whenever"), class{never, true, false}},
		{"plain 4xx", 404, "", class{never, true, false}},
		{"request timeout", 408, "", class{backoff, false, true}},
		{"too early", 425, "", class{backoff, false, true}},
		{"throttled", 429, "", class{backoff, false, true}},
		{"server error", 500, "", class{backoff, false, true}},
		{"unavailable", 503, "not json", class{backoff, false, true}},
		{"401", 401, "", class{never, false, false}},
		// The catalog says never; the refreshed group claim still keeps it from being permanent.
		{"403 group revalidation", 403, wire("group_revalidation_required", "after_refresh"), class{never, false, false}},
		{"403 expired credential", 403, wire("credential_expired", "after_refresh"), class{refresh, false, false}},
		{"403 revalidation", 403, wire("revalidation_required", "after_refresh"), class{refresh, false, false}},
		{"403 wrong class", 403, wire(string(gen.ErrorUnauthorizedCredentialClass), "never"), class{never, true, false}},
	}
	for _, test := range cases {
		_, err := replying(t, test.status, test.body).GetSwitchHandoff(ctx, instanceToken, switchID)
		var failure *control.ProtocolError
		if !errors.As(err, &failure) || failure.Status != test.status {
			t.Errorf("%s: err = %v, want status %d", test.name, err, test.status)
			continue
		}
		if strings.HasPrefix(test.body, "{") && !strings.Contains(test.body, `"`+failure.Code+`"`) || control.HTTPStatus(err) != test.status {
			t.Errorf("%s: code %q status %d", test.name, failure.Code, control.HTTPStatus(err))
		}
		if got := classOf(t, err); got != test.want {
			t.Errorf("%s: class = %+v, want %+v", test.name, got, test.want)
		}
		refreshable := test.status == 401 || (test.status == 403 && !test.want.permanent)
		if failure.Refreshable() != refreshable {
			t.Errorf("%s: Refreshable() = %v", test.name, !refreshable)
		}
	}
}

func TestTransportFailureIsAmbiguous(t *testing.T) {
	t.Parallel()
	cause := errors.New("connection reset")
	client := clientOver(t, func(*http.Request) (*http.Response, error) { return nil, cause })

	_, err := client.GetSwitchHandoff(ctx, instanceToken, switchID)

	if !errors.Is(err, cause) {
		t.Fatalf("err = %v does not wrap the transport cause", err)
	}
	if got, want := classOf(t, err), (class{gen.RetryBackoff, false, true}); got != want {
		t.Fatalf("class = %+v, want %+v", got, want)
	}
}

// Only a 2xx proves Control accepted the request, so only an unusable 2xx
// leaves the outcome unknown.
func TestUnreadableResponseClassification(t *testing.T) {
	t.Parallel()
	cut := errors.New("cut off")
	truncated := func() io.Reader { return io.MultiReader(strings.NewReader(`{"e`), iotest.ErrReader(cut)) }
	oversized := func() io.Reader { return bytes.NewReader(make([]byte, 1<<20+1)) }
	malformed := func() io.Reader { return strings.NewReader(`{"e`) }
	cases := []struct {
		name       string
		status     int
		body       func() io.Reader
		unreadable bool
		want       class
	}{
		{"truncated 4xx", 400, truncated, true, class{gen.RetryNever, true, false}},
		{"oversized 4xx", 409, oversized, true, class{gen.RetryNever, true, false}},
		{"unreadable 403 may be refreshable", 403, truncated, true, class{gen.RetryNever, false, false}},
		{"truncated 2xx", 200, truncated, true, class{gen.RetryBackoff, false, true}},
		{"oversized 2xx", 200, oversized, true, class{gen.RetryBackoff, false, true}},
		{"malformed 2xx", 200, malformed, false, class{gen.RetryBackoff, false, true}},
	}
	for _, test := range cases {
		_, err := answering(t, test.status, test.body()).GetSwitchHandoff(ctx, instanceToken, switchID)
		var failure *control.ProtocolError
		if !errors.As(err, &failure) {
			t.Errorf("%s: err = %v", test.name, err)
			continue
		}
		if failure.Status != test.status || (failure.BodyReadErr != nil) != test.unreadable ||
			failure.AmbiguousResponse != test.want.ambiguous {
			t.Errorf("%s: %+v", test.name, failure)
		}
		if strings.HasPrefix(test.name, "truncated") && !errors.Is(err, cut) {
			t.Errorf("%s: cause not wrapped: %v", test.name, err)
		}
		if got := classOf(t, err); got != test.want {
			t.Errorf("%s: class = %+v, want %+v", test.name, got, test.want)
		}
	}
}

func TestPreSendFailureNeverReachesTheWire(t *testing.T) {
	t.Parallel()
	client := clientOver(t, func(request *http.Request) (*http.Response, error) {
		t.Errorf("sent %s %s", request.Method, request.URL.Path)
		return nil, errors.New("unexpected")
	})

	_, invalid := client.StartTurnBodyWithReceipt(ctx, "run-token", runID, []byte(`{"turn_id":"turn-1"}`))
	if !control.IsRequestValidationFailure(invalid) || control.IsAmbiguous(invalid) {
		t.Errorf("schema violation: %v", invalid)
	}

	_, missing := client.GetSwitchHandoff(ctx, " ", switchID)
	var failure *control.ProtocolError
	if !errors.As(missing, &failure) || failure.Code != string(gen.ErrorUnauthorizedCredentialClass) || control.IsAmbiguous(missing) {
		t.Fatalf("missing credential: %v", missing)
	}
	if !strings.Contains(missing.Error(), string(control.CredentialPrivileged)) {
		t.Errorf("error does not name the required class: %v", missing)
	}
}
