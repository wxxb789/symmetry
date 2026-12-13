package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
)

const maxResponseBytes = 1 << 20

// CredentialClass names the bearer class a control operation accepts.
type CredentialClass string

const (
	CredentialNone       CredentialClass = "none"
	CredentialRun        CredentialClass = "run_or_instance_token"
	CredentialInstance   CredentialClass = "instance_token"
	CredentialMCP        CredentialClass = "mcp_token"
	CredentialPrivileged CredentialClass = "instance_token_privileged"
)

// New validates the control URL and builds a redirect-free client.
func New(baseURL string) (*Client, error) {
	return newClient(baseURL, nil)
}

// NewWithHTTPClient builds a client over a caller-supplied test transport while
// preserving URL policy and redirect refusal.
func NewWithHTTPClient(baseURL string, httpClient *http.Client) (*Client, error) {
	return newClient(baseURL, httpClient)
}

func newClient(baseURL string, httpClient *http.Client) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse control URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("control URL must use http or https")
	}
	if parsed.Scheme == "http" && !isLoopback(parsed.Hostname()) {
		return nil, errors.New("control URL must use https outside loopback development")
	}

	validator, err := contracts.Shared()
	if err != nil {
		return nil, fmt.Errorf("compile contracts: %w", err)
	}

	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	} else {
		cloned := *client
		client = &cloned
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	client.Timeout = 30 * time.Second

	return &Client{baseURL: parsed, validator: validator, http: client}, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type wireRequest struct {
	Method          string
	Path            string
	Class           CredentialClass
	Token           string
	IdempotencyKey  string
	Body            []byte
	ContentType     string
	ContentEncoding string
	RequestSchema   string
	RawBody         bool
	Opaque          bool
	MaxResponse     int64
}

type wireResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

func (c *Client) send(ctx context.Context, request wireRequest) (*wireResponse, error) {
	class := request.Class
	if class == "" {
		class = credentialClassFor(request.Method, request.Path)
	}
	if class != CredentialNone && strings.TrimSpace(request.Token) == "" {
		return nil, &ProtocolError{
			Code:   string(gen.ErrorUnauthorizedCredentialClass),
			Detail: fmt.Sprintf("%s %s requires %s", request.Method, request.Path, class),
		}
	}
	if request.Body != nil && !request.RawBody && !request.Opaque && c.scrub != nil {
		scrubbed, err := c.scrub(request.Body)
		if err != nil {
			return nil, fmt.Errorf("scrub control request: %w", err)
		}
		request.Body = scrubbed
	}
	if request.Body != nil && !request.RawBody {
		if err := c.validateRequest(request.RequestSchema, request.Body); err != nil {
			return nil, err
		}
	}

	pathOnly, rawQuery, hasQuery := strings.Cut(request.Path, "?")
	endpoint := c.baseURL.JoinPath(pathOnly)
	if hasQuery {
		endpoint.RawQuery = rawQuery
	}

	var reader io.Reader
	if request.Body != nil {
		reader = bytes.NewReader(request.Body)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, request.Method, endpoint.String(), reader)
	if err != nil {
		return nil, err
	}
	httpRequest.Header.Set("accept", "application/json")
	httpRequest.Header.Set(gen.ProtocolVersionHeader, gen.ProtocolVersion)
	if request.Body != nil {
		contentType := request.ContentType
		if contentType == "" {
			contentType = "application/json"
		}
		httpRequest.Header.Set("content-type", contentType)
	}
	if request.ContentEncoding != "" {
		httpRequest.Header.Set("content-encoding", request.ContentEncoding)
	}
	if request.Token != "" {
		httpRequest.Header.Set("authorization", "Bearer "+request.Token)
	}
	if request.IdempotencyKey != "" {
		httpRequest.Header.Set("idempotency-key", request.IdempotencyKey)
	}

	response, err := c.http.Do(httpRequest)
	if err != nil {
		return nil, &ProtocolError{Detail: fmt.Sprintf("control request %s", request.Path), Cause: err}
	}
	defer response.Body.Close()

	limit := request.MaxResponse
	if limit <= 0 || limit > maxResponseBytes {
		limit = maxResponseBytes
	}
	payload, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		readErr := fmt.Errorf("read %s response: %w", request.Path, err)
		if response.StatusCode >= 400 {
			return nil, &ProtocolError{Status: response.StatusCode, BodyReadErr: readErr}
		}
		return nil, readErr
	}
	if int64(len(payload)) > limit {
		sizeErr := fmt.Errorf("control response for %s exceeds %d bytes", strings.TrimSpace(request.Path), limit)
		if response.StatusCode >= 400 {
			return nil, &ProtocolError{Status: response.StatusCode, BodyReadErr: sizeErr}
		}
		return nil, sizeErr
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		wireErr := parseWireError(payload)
		return nil, &ProtocolError{
			Status:      response.StatusCode,
			Code:        wireErr.Code,
			Retry:       wireErr.Retry,
			Detail:      wireErr.Detail,
			BodyReadErr: nil,
		}
	}
	return &wireResponse{Status: response.StatusCode, Header: response.Header, Body: payload}, nil
}

func (c *Client) validateRequest(schemaName string, body []byte) error {
	if failure := contracts.ScanWireJSON(body); failure != nil {
		return fmt.Errorf("scan control request: %w", failure)
	}
	if schemaName == "" {
		return nil
	}
	value, err := decodeWireValue(body)
	if err != nil {
		return fmt.Errorf("decode control request for %s: %w", schemaName, err)
	}
	if err := c.validator.Validate(schemaName, value); err != nil {
		return fmt.Errorf("validate %s request: %w", schemaName, err)
	}
	return nil
}

func decodeWireValue(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return normalizeIntegralNumbers(value), nil
}

func normalizeIntegralNumbers(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			typed[key] = normalizeIntegralNumbers(nested)
		}
		return typed
	case []any:
		for index, nested := range typed {
			typed[index] = normalizeIntegralNumbers(nested)
		}
		return typed
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer
		}
		if number, err := typed.Float64(); err == nil {
			if math.Trunc(number) == number && number >= -9007199254740991 && number <= 9007199254740991 {
				return int64(number)
			}
		}
		return typed
	default:
		return value
	}
}

type wireErrorBody struct {
	Code   string               `json:"code"`
	Error  string               `json:"error"`
	Retry  gen.RetryDisposition `json:"retry"`
	Detail string               `json:"detail"`
}

func parseWireError(body []byte) wireErrorBody {
	if contracts.ScanWireJSON(body) != nil {
		return wireErrorBody{}
	}
	var payload wireErrorBody
	if err := json.Unmarshal(body, &payload); err != nil {
		return wireErrorBody{}
	}
	payload.Code = firstNonEmpty(payload.Code, payload.Error)
	return payload
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func credentialClassFor(method, path string) CredentialClass {
	switch {
	case path == "/api/v2/auth/config":
		return CredentialNone
	case strings.HasSuffix(path, "/instances/enroll"):
		return CredentialNone
	case strings.HasSuffix(path, "/re-enroll"):
		return CredentialNone
	case method == http.MethodPost && strings.HasPrefix(path, "/mcp/"):
		return CredentialMCP
	case strings.HasPrefix(path, "/api/v2/runs/"):
		return CredentialRun
	default:
		return CredentialPrivileged
	}
}

// ValidateContract validates one raw JSON document against a compiled schema
// without sending it, so a caller can pre-validate a decoded transport payload.
func (c *Client) ValidateContract(schemaName string, raw []byte) error {
	return c.validateRequest(schemaName, raw)
}

// ArchiveIngest posts one compressed archive batch and returns the bounded raw ACK.
func (c *Client) ArchiveIngest(ctx context.Context, instanceToken string, payload []byte) ([]byte, error) {
	response, err := c.send(ctx, wireRequest{
		Method:          http.MethodPost,
		Path:            "/api/v2/archive/ingest",
		Class:           CredentialPrivileged,
		Token:           instanceToken,
		Body:            payload,
		ContentType:     "application/json",
		ContentEncoding: "gzip",
		RawBody:         true,
	})
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}

// MCPCall forwards one JSON-RPC frame to the Control MCP endpoint and returns
// the bounded response body. MCP frames are client-originated JSON-RPC (numeric
// ids are legal), so only the strict raw-JSON scan applies.
func (c *Client) MCPCall(ctx context.Context, mcpToken, mcpPath string, frame []byte) ([]byte, error) {
	response, err := c.send(ctx, wireRequest{
		Method: http.MethodPost,
		Path:   mcpPath,
		Class:  CredentialMCP,
		Token:  mcpToken,
		Body:   frame,
	})
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}
