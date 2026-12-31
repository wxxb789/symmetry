package controltest_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

// net/http would silently resend a keyed request over a reused connection.
func TestDropReachesACallerThatSendsAnIdempotencyKey(t *testing.T) {
	t.Parallel()
	control := controltest.New(t)
	control.Handle(http.MethodPost, "/ack", "", controltest.Script(
		controltest.JSON(http.StatusOK, "first"),
		controltest.Drop(),
		controltest.JSON(http.StatusOK, "third"),
	))
	client := &http.Client{Transport: &http.Transport{}}
	send := func() error {
		request, err := http.NewRequest(http.MethodPost, control.URL()+"/ack", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set(gen.ProtocolVersionHeader, gen.ProtocolVersion)
		request.Header.Set("idempotency-key", "key")
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}

	if err := send(); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if err := send(); err == nil {
		t.Fatal("dropped reply was not observed by the caller")
	}
	if got := len(control.Requests()); got != 2 {
		t.Fatalf("control received %d requests, want 2", got)
	}
}
