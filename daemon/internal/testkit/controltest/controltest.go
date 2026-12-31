// Package controltest wires the contractfake Control to a test. It is test
// infrastructure and must not be imported by production code.
package controltest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
)

// Control is a contractfake.Control served without connection reuse.
// net/http silently resends a request carrying an idempotency-key when a reused
// connection fails before any response, which would hide every Drop.
type Control struct {
	*contractfake.Control
	front *httptest.Server
}

// URL returns the base URL to give the code under test.
func (c *Control) URL() string { return c.front.URL }

// New starts a Control fake that is closed with the test and fails it on any
// observed contract violation. A test that sends invalid requests on purpose
// uses contractfake.New directly.
func New(t testing.TB) *Control {
	t.Helper()
	fake, err := contractfake.New()
	if err != nil {
		t.Fatalf("start control fake: %v", err)
	}
	backend, err := url.Parse(fake.URL())
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewUnstartedServer(&httputil.ReverseProxy{
		Rewrite:   func(request *httputil.ProxyRequest) { request.SetURL(backend) },
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		// The fake aborted: pass the lost response on to the caller.
		ErrorHandler: func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) },
	})
	front.Config.SetKeepAlivesEnabled(false)
	front.Start()
	t.Cleanup(func() {
		front.Close()
		fake.Close()
		for _, violation := range fake.Violations() {
			t.Errorf("control contract violation: %s", violation)
		}
	})
	return &Control{Control: fake, front: front}
}

// Reply is one scripted response.
type Reply struct {
	Status int
	Body   []byte
	// Drop aborts the connection after the request is received, so the caller
	// cannot know whether Control applied it (a lost acknowledgement).
	Drop bool
}

// JSON replies status with value encoded as JSON.
func JSON(status int, value any) Reply {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return Reply{Status: status, Body: body}
}

// Error replies status with a canonical WireError.
func Error(status int, code gen.ErrorCode) Reply {
	return Reply{Status: status, Body: contractfake.EncodeError(code, "scripted")}
}

// Drop loses the response.
func Drop() Reply { return Reply{Drop: true} }

// Script answers successive requests with replies in order and repeats the last
// one. At least one reply is required.
func Script(replies ...Reply) contractfake.Handler {
	if len(replies) == 0 {
		panic("controltest: empty script")
	}
	var mu sync.Mutex
	next := 0
	return func(contractfake.Request) (int, []byte) {
		mu.Lock()
		reply := replies[next]
		next = min(next+1, len(replies)-1)
		mu.Unlock()
		if reply.Drop {
			panic(http.ErrAbortHandler)
		}
		return reply.Status, reply.Body
	}
}
