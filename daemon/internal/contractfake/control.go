// Package contractfake provides contract-checked Control fakes for daemon tests.
package contractfake

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
)

// Request is one observed control request.
type Request struct {
	Method string
	Path   string
	Header http.Header
	Body   []byte
}

// Handler answers one exact method/path pair.
type Handler func(Request) (status int, body []byte)

type route struct {
	requestSchema string
	handler       Handler
}

// Control is one contract-checked HTTP fake for the daemon control plane.
type Control struct {
	server    *httptest.Server
	validator *contracts.Validator

	mu         sync.Mutex
	routes     map[string]route
	requests   []Request
	violations []string
}

// New starts a loopback Control fake.
func New() (*Control, error) {
	validator, err := contracts.NewValidator()
	if err != nil {
		return nil, err
	}
	control := &Control{validator: validator, routes: map[string]route{}}
	control.server = httptest.NewServer(http.HandlerFunc(control.serveHTTP))
	return control, nil
}

// URL returns the fake's base URL.
func (c *Control) URL() string { return c.server.URL }

// Close stops the fake.
func (c *Control) Close() { c.server.Close() }

// Handle registers an exact route with an optional request schema check.
func (c *Control) Handle(method, path, requestSchema string, handler Handler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.routes[method+" "+path] = route{requestSchema: requestSchema, handler: handler}
}

// HandleJSON registers a fixed JSON response.
func (c *Control) HandleJSON(method, path, requestSchema string, status int, response any) {
	c.Handle(method, path, requestSchema, func(Request) (int, []byte) {
		if response == nil {
			return status, nil
		}
		raw, err := json.Marshal(response)
		if err != nil {
			return http.StatusInternalServerError, nil
		}
		return status, raw
	})
}

// Requests returns every observed request in arrival order.
func (c *Control) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Request, len(c.requests))
	copy(out, c.requests)
	return out
}

// Violations lists contract breaches observed by the fake.
func (c *Control) Violations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.violations))
	copy(out, c.violations)
	return out
}

func (c *Control) violate(message string) {
	c.mu.Lock()
	c.violations = append(c.violations, message)
	c.mu.Unlock()
}

func (c *Control) serveHTTP(writer http.ResponseWriter, request *http.Request) {
	body, err := io.ReadAll(io.LimitReader(request.Body, 8<<20))
	if err != nil {
		http.Error(writer, "read body", http.StatusBadRequest)
		return
	}
	observed := Request{
		Method: request.Method,
		Path:   request.URL.Path,
		Header: request.Header.Clone(),
		Body:   body,
	}
	c.mu.Lock()
	c.requests = append(c.requests, observed)
	registered, ok := c.routes[request.Method+" "+request.URL.Path]
	c.mu.Unlock()

	if got := request.Header.Get(gen.ProtocolVersionHeader); got != gen.ProtocolVersion {
		c.violate("missing protocol version on " + request.Method + " " + request.URL.Path)
		http.Error(writer, "protocol version mismatch", http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(body)) > 0 && request.Header.Get("content-encoding") != "gzip" {
		if failure := contracts.ScanWireJSON(body); failure != nil {
			c.violate("invalid wire JSON on " + request.Method + " " + request.URL.Path + ": " + failure.Error())
			http.Error(writer, "invalid wire json", http.StatusBadRequest)
			return
		}
		if ok && registered.requestSchema != "" {
			var value any
			if err := json.Unmarshal(body, &value); err != nil {
				c.violate("decode request for " + registered.requestSchema)
				http.Error(writer, "decode request", http.StatusBadRequest)
				return
			}
			if err := c.validator.Validate(registered.requestSchema, value); err != nil {
				c.violate("request schema " + registered.requestSchema + " on " + request.URL.Path + ": " + err.Error())
				http.Error(writer, "request schema invalid", http.StatusBadRequest)
				return
			}
		}
	}
	if !ok {
		http.NotFound(writer, request)
		return
	}
	status, response := registered.handler(observed)
	if status == 0 {
		status = http.StatusOK
	}
	writer.Header().Set("content-type", "application/json")
	writer.WriteHeader(status)
	if len(response) > 0 {
		_, _ = writer.Write(response)
	}
}

// EncodeError builds one canonical WireError body.
func EncodeError(code gen.ErrorCode, detail string) []byte {
	raw, _ := json.Marshal(gen.WireError{
		Error:  code,
		Retry:  gen.ErrorRetry[code],
		Detail: detail,
	})
	return raw
}
