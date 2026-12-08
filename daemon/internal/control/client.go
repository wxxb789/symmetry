// Package control provides a strict, single-request HTTP client for protocol v1.
package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

const defaultMaxResponseBytes int64 = 1 << 20

var errRedirectNotAllowed = errors.New("control client does not allow redirects")

// ErrorCode is a control-plane error that callers can branch on safely.
type ErrorCode string

const (
	InvalidRequest       ErrorCode = "invalid_request"
	Unauthenticated      ErrorCode = "unauthenticated"
	Forbidden            ErrorCode = "forbidden"
	NotFound             ErrorCode = "not_found"
	CapacityExhausted    ErrorCode = "capacity_exhausted"
	IdempotencyConflict  ErrorCode = "idempotency_conflict"
	OwnershipLost        ErrorCode = "ownership_lost"
	TerminalGraceExpired ErrorCode = "terminal_grace_expired"
	StateConflict        ErrorCode = "state_conflict"
	AssignmentExpired    ErrorCode = "assignment_expired"
	InvalidTransition    ErrorCode = "invalid_transition"
	RateLimited          ErrorCode = "rate_limited"
	ServiceUnavailable   ErrorCode = "service_unavailable"
	UnexpectedHTTPStatus ErrorCode = "unexpected_http_status"
)

// APIError describes a non-success response returned by the control plane.
type APIError struct {
	StatusCode int
	Code       ErrorCode
	Message    string
	// Details preserves the optional structured error details returned by the
	// control plane, including per-item evidence batch conflict diagnostics.
	Details                      json.RawMessage
	EvidenceBatchConflictDetails *contracts.SymmetryEvidenceBatchConflictDetailsV1
	RetryAfter                   time.Duration
	retryAfterSet                bool
	detailsDecodeErr             error
}

// ResponseError marks a malformed or unexpected successful control-plane response.
// It preserves the underlying cause for diagnostics while remaining permanent for
// retry classification.
type ResponseError struct {
	cause error
}

func (err *ResponseError) Error() string { return err.cause.Error() }

func (err *ResponseError) Unwrap() error { return err.cause }

func responseErrorf(format string, arguments ...any) error {
	return &ResponseError{cause: fmt.Errorf(format, arguments...)}
}

func (err *APIError) Error() string {
	if err.Message == "" {
		return fmt.Sprintf("control API error: %s (HTTP %d)", err.Code, err.StatusCode)
	}
	return fmt.Sprintf("control API error: %s (HTTP %d): %s", err.Code, err.StatusCode, err.Message)
}

// IsOwnershipLost reports whether a request was rejected because its fence is stale.
func IsOwnershipLost(err error) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.Code == OwnershipLost
}

// IsTerminalGraceExpired reports that terminal-only delivery exceeded its
// generation-scoped grace window.
func IsTerminalGraceExpired(err error) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.Code == TerminalGraceExpired
}

// Option changes construction-time HTTP transport behavior.
type Option func(*transport)

// WithMaxResponseBytes bounds every successful and error response body.
func WithMaxResponseBytes(limit int64) Option {
	return func(transport *transport) {
		if limit > 0 {
			transport.maxResponseBytes = limit
		}
	}
}

type transport struct {
	baseURL          *url.URL
	httpClient       *http.Client
	maxResponseBytes int64
}

// Client invokes machine-authenticated protocol v1 daemon endpoints. It never retries requests.
type Client struct {
	*transport
	machineToken string
}

// EnrollmentClient invokes enrollment with an explicitly supplied one-time token.
type EnrollmentClient struct {
	*transport
}

// NewClient creates a machine-authenticated client. baseURL is the API prefix,
// for example https://control.example.test/api.
func NewClient(baseURL, machineToken string, httpClient *http.Client, options ...Option) (*Client, error) {
	if strings.TrimSpace(machineToken) == "" {
		return nil, errors.New("machine token must not be empty")
	}
	transport, err := newTransport(baseURL, httpClient, options...)
	if err != nil {
		return nil, err
	}
	return &Client{transport: transport, machineToken: machineToken}, nil
}

// NewEnrollmentClient creates a client that can only authenticate enrollment
// requests with an explicitly supplied one-time enrollment token.
func NewEnrollmentClient(baseURL string, httpClient *http.Client, options ...Option) (*EnrollmentClient, error) {
	transport, err := newTransport(baseURL, httpClient, options...)
	if err != nil {
		return nil, err
	}
	return &EnrollmentClient{transport: transport}, nil
}

func newTransport(baseURL string, httpClient *http.Client, options ...Option) (*transport, error) {
	parsed, err := parseBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	clonedHTTPClient := *httpClient
	clonedHTTPClient.CheckRedirect = func(request *http.Request, _ []*http.Request) error {
		return fmt.Errorf("%w: %s", errRedirectNotAllowed, request.URL.Redacted())
	}
	transport := &transport{
		baseURL:          parsed,
		httpClient:       &clonedHTTPClient,
		maxResponseBytes: defaultMaxResponseBytes,
	}
	for _, option := range options {
		if option != nil {
			option(transport)
		}
	}
	return transport, nil
}

func parseBaseURL(value string) (*url.URL, error) {
	parsed, err := url.ParseRequestURI(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(value, "#") {
		return nil, errors.New("base URL must be an absolute http or https URL without credentials, query, or fragment")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if parsed.Path == "" {
		parsed.Path = "/api"
	}
	return parsed, nil
}

// Enroll registers a machine using a one-time enrollment bearer token.
func (client *EnrollmentClient) Enroll(ctx context.Context, enrollmentToken, idempotencyKey string, request protocol.EnrollRequest) (protocol.EnrollResponse, error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return protocol.EnrollResponse{}, errors.New("idempotency key must not be empty")
	}
	if strings.TrimSpace(request.MachineToken) == "" {
		return protocol.EnrollResponse{}, errors.New("machine token must not be empty")
	}
	var response protocol.EnrollResponse
	statusCode, err := client.requestWithStatus(ctx, http.MethodPost, "v1/machines", nil, enrollmentToken, idempotencyKey, request, &response)
	if err != nil {
		return protocol.EnrollResponse{}, err
	}
	if statusCode != http.StatusOK && statusCode != http.StatusCreated {
		return protocol.EnrollResponse{}, responseErrorf("invalid enroll response: expected HTTP 200 or 201, got HTTP %d", statusCode)
	}
	if err := validateEnrollResponse(request, response); err != nil {
		return protocol.EnrollResponse{}, err
	}
	return response, nil
}

// RegisterSession registers a daemon instance and its configured runtimes.
func (client *Client) RegisterSession(ctx context.Context, machineID, daemonInstanceID string, request protocol.SessionRegistrationRequest) (protocol.SessionRegistrationResponse, error) {
	if err := validatePathID("machine ID", machineID); err != nil {
		return protocol.SessionRegistrationResponse{}, err
	}
	if err := validatePathID("daemon instance ID", daemonInstanceID); err != nil {
		return protocol.SessionRegistrationResponse{}, err
	}
	if err := request.Validate(); err != nil {
		return protocol.SessionRegistrationResponse{}, fmt.Errorf("validate session registration: %w", err)
	}
	var response protocol.SessionRegistrationResponse
	endpoint := "v1/machines/" + machineID + "/sessions/" + daemonInstanceID
	if err := client.machineRequest(ctx, http.MethodPut, endpoint, nil, "", request, &response); err != nil {
		return protocol.SessionRegistrationResponse{}, err
	}
	if err := validateSessionResponse(request, response); err != nil {
		return protocol.SessionRegistrationResponse{}, err
	}
	return response, nil
}

// Heartbeat reports all active runs and returns the latest runtime snapshot.
func (client *Client) Heartbeat(ctx context.Context, runtimeID string, request protocol.RuntimeHeartbeatRequest) (protocol.RuntimeSnapshot, error) {
	if err := validatePathID("runtime ID", runtimeID); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	var response protocol.RuntimeSnapshot
	if err := client.machineRequest(ctx, http.MethodPatch, "v1/runtimes/"+runtimeID, nil, "", request, &response); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	if err := validateRuntimeSnapshot(response); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	return response, nil
}

// Dispatch fetches the non-destructive current snapshot for a runtime.
func (client *Client) Dispatch(ctx context.Context, runtimeID string, runtimeEpoch int64) (protocol.RuntimeSnapshot, error) {
	if err := validatePathID("runtime ID", runtimeID); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	var response protocol.RuntimeSnapshot
	query := url.Values{"runtime_epoch": []string{strconv.FormatInt(runtimeEpoch, 10)}}
	if err := client.machineRequest(ctx, http.MethodGet, "v1/runtimes/"+runtimeID+"/dispatch", query, "", nil, &response); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	if err := validateRuntimeSnapshot(response); err != nil {
		return protocol.RuntimeSnapshot{}, err
	}
	return response, nil
}

// Claim claims an assignment. The caller owns claim-ID persistence and retries.
func (client *Client) Claim(ctx context.Context, runID string, request protocol.ClaimRequest) (protocol.ClaimResponse, error) {
	if err := validatePathID("run ID", runID); err != nil {
		return protocol.ClaimResponse{}, err
	}
	if err := validatePathID("claim ID", request.ClaimID); err != nil {
		return protocol.ClaimResponse{}, err
	}
	var response protocol.ClaimResponse
	body := struct {
		RuntimeID    string `json:"runtime_id"`
		RuntimeEpoch int64  `json:"runtime_epoch"`
		Generation   int64  `json:"generation"`
	}{RuntimeID: request.RuntimeID, RuntimeEpoch: request.RuntimeEpoch, Generation: request.Generation}
	endpoint := "v1/runs/" + runID + "/claims/" + request.ClaimID
	if err := client.machineRequest(ctx, http.MethodPut, endpoint, nil, "", body, &response); err != nil {
		return protocol.ClaimResponse{}, err
	}
	if err := validateClaimResponse(runID, request, response); err != nil {
		return protocol.ClaimResponse{}, err
	}
	return response, nil
}

// RenewLease extends an unexpired lease with the caller-supplied fence.
func (client *Client) RenewLease(ctx context.Context, runID string, request protocol.LeaseHeartbeatRequest) (protocol.LeaseHeartbeatResponse, error) {
	if err := validatePathID("run ID", runID); err != nil {
		return protocol.LeaseHeartbeatResponse{}, err
	}
	var response protocol.LeaseHeartbeatResponse
	if err := client.machineRequest(ctx, http.MethodPatch, "v1/runs/"+runID+"/lease", nil, "", request, &response); err != nil {
		return protocol.LeaseHeartbeatResponse{}, err
	}
	if err := validateLeaseHeartbeatResponse(response); err != nil {
		return protocol.LeaseHeartbeatResponse{}, err
	}
	return response, nil
}

// AppendEvents appends caller-identified events without a retry policy.
func (client *Client) AppendEvents(ctx context.Context, runID string, request protocol.AppendEventsRequest) error {
	if err := validatePathID("run ID", runID); err != nil {
		return err
	}
	return client.requestNoContent(ctx, http.MethodPost, "v1/runs/"+runID+"/events", nil, client.machineToken, "", request)
}

// Transition applies a caller-identified lifecycle transition without a retry policy.
func (client *Client) Transition(ctx context.Context, runID string, request protocol.StateTransitionRequest) error {
	if err := validatePathID("run ID", runID); err != nil {
		return err
	}
	if err := validatePathID("transition ID", request.TransitionID); err != nil {
		return err
	}
	body := struct {
		protocol.Fence
		State   string          `json:"state"`
		Payload json.RawMessage `json:"payload"`
	}{Fence: request.Fence, State: request.State, Payload: request.Payload}
	endpoint := "v1/runs/" + runID + "/transitions/" + request.TransitionID
	var response protocol.Run
	statusCode, err := client.requestWithStatus(ctx, http.MethodPut, endpoint, nil, client.machineToken, "", body, &response)
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK {
		return responseErrorf("invalid transition response: expected HTTP 200 OK, got HTTP %d", statusCode)
	}
	if err := validateTransitionResponse(runID, request, response); err != nil {
		return responseErrorf("%v", err)
	}
	return nil
}

// Reconcile compares the caller's local run journal with durable control-plane state.
func (client *Client) Reconcile(ctx context.Context, runtimeID string, request protocol.ReconcileRequest) (protocol.ReconcileResponse, error) {
	if err := validatePathID("runtime ID", runtimeID); err != nil {
		return protocol.ReconcileResponse{}, err
	}
	var response protocol.ReconcileResponse
	if err := client.machineRequest(ctx, http.MethodPut, "v1/runtimes/"+runtimeID+"/reconciliation", nil, "", request, &response); err != nil {
		return protocol.ReconcileResponse{}, err
	}
	if err := validateReconcileResponse(response); err != nil {
		return protocol.ReconcileResponse{}, err
	}
	return response, nil
}

// AcknowledgeCommand records command delivery with the caller-supplied ack ID.
func (client *Client) AcknowledgeCommand(ctx context.Context, commandID string, request protocol.CommandAcknowledgement) error {
	if err := validatePathID("command ID", commandID); err != nil {
		return err
	}
	if commandID != request.CommandID {
		return errors.New("command ID does not match acknowledgement body")
	}
	if err := validatePathID("acknowledgement ID", request.AckID); err != nil {
		return err
	}
	body := struct {
		protocol.Fence
		RunID   string `json:"run_id"`
		Outcome string `json:"outcome"`
	}{Fence: request.Fence, RunID: request.RunID, Outcome: request.Outcome}
	endpoint := "v1/commands/" + commandID + "/acknowledgements/" + request.AckID
	var response protocol.TaskCommand
	statusCode, err := client.requestWithStatus(ctx, http.MethodPut, endpoint, nil, client.machineToken, "", body, &response)
	if err != nil {
		return err
	}
	if statusCode != http.StatusOK {
		return responseErrorf("invalid acknowledge command response: expected HTTP 200 OK, got HTTP %d", statusCode)
	}
	if err := validateAcknowledgementResponse(commandID, request, response); err != nil {
		return responseErrorf("%v", err)
	}
	return nil
}

// RetryDelay classifies a failed request and selects a retry delay. It does not
// perform retries; callers retain their own retry and liveness policies.
func RetryDelay(ctx context.Context, err error, fallback time.Duration) (time.Duration, bool) {
	if err == nil || (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled) {
		return 0, false
	}
	var apiError *APIError
	if errors.As(err, &apiError) {
		if apiError.StatusCode != http.StatusTooManyRequests && apiError.StatusCode < http.StatusInternalServerError {
			return 0, false
		}
		if apiError.retryAfterSet || apiError.RetryAfter > 0 {
			return apiError.RetryAfter, true
		}
		return fallback, true
	}
	var responseError *ResponseError
	if errors.As(err, &responseError) {
		return 0, false
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		if retryableTransportCause(urlError.Err) {
			return fallback, true
		}
		return 0, false
	}
	if retryableTransportCause(err) {
		return fallback, true
	}
	return 0, false
}

func retryableTransportCause(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError)
}

func (client *Client) machineRequest(ctx context.Context, method, endpoint string, query url.Values, idempotencyKey string, request, response any) error {
	return client.request(ctx, method, endpoint, query, client.machineToken, idempotencyKey, request, response)
}

func (client *Client) requestGoal(ctx context.Context, method, endpoint string, query url.Values, idempotencyKey string, request, response any) error {
	_, err := client.requestGoalWithStatus(ctx, method, endpoint, query, idempotencyKey, request, response)
	return err
}

func (client *Client) requestGoalWithStatus(ctx context.Context, method, endpoint string, query url.Values, idempotencyKey string, request, response any) (int, error) {
	statusCode, responseBody, oversized, err := client.perform(ctx, method, endpoint, query, client.machineToken, idempotencyKey, request)
	if err != nil {
		return 0, err
	}
	if oversized {
		return 0, responseErrorf("response body exceeds %d bytes", client.maxResponseBytes)
	}
	if response == nil {
		return statusCode, nil
	}
	if err := decodeResponseJSON(responseDecodeTyped, "", responseBody, response); err != nil {
		return 0, responseErrorf("decode strict goal response: %w", err)
	}
	return statusCode, nil
}

func (client *Client) requestGoalContractWithStatus(ctx context.Context, method, endpoint string, query url.Values, idempotencyKey string, request any, envelope contracts.Envelope, response any) (int, error) {
	statusCode, responseBody, oversized, err := client.perform(ctx, method, endpoint, query, client.machineToken, idempotencyKey, request)
	if err != nil {
		return 0, err
	}
	if oversized {
		return 0, responseErrorf("response body exceeds %d bytes", client.maxResponseBytes)
	}
	if err := decodeResponseJSON(responseDecodeSchema, envelope, responseBody, response); err != nil {
		return 0, responseErrorf("decode strict goal response: %w", err)
	}
	return statusCode, nil
}

func (client *transport) request(ctx context.Context, method, endpoint string, query url.Values, token, idempotencyKey string, request, response any) error {
	_, err := client.requestWithStatus(ctx, method, endpoint, query, token, idempotencyKey, request, response)
	return err
}

func (client *transport) requestWithStatus(ctx context.Context, method, endpoint string, query url.Values, token, idempotencyKey string, request, response any) (int, error) {
	statusCode, responseBody, oversized, err := client.perform(ctx, method, endpoint, query, token, idempotencyKey, request)
	if err != nil {
		return 0, err
	}
	if oversized {
		return 0, responseErrorf("response body exceeds %d bytes", client.maxResponseBytes)
	}
	if response == nil && len(responseBody) == 0 {
		return statusCode, nil
	}
	if response == nil {
		var discarded any
		if err := decodeResponseJSON(responseDecodeLegacy, "", responseBody, &discarded); err != nil {
			return 0, responseErrorf("decode response: %w", err)
		}
		return statusCode, nil
	}
	if err := decodeResponseJSON(responseDecodeLegacy, "", responseBody, response); err != nil {
		return 0, responseErrorf("decode response: %w", err)
	}
	return statusCode, nil
}

func (client *transport) requestNoContent(ctx context.Context, method, endpoint string, query url.Values, token, idempotencyKey string, request any) error {
	statusCode, responseBody, oversized, err := client.perform(ctx, method, endpoint, query, token, idempotencyKey, request)
	if err != nil {
		return err
	}
	if statusCode != http.StatusNoContent {
		return responseErrorf("invalid append events response: expected HTTP 204 No Content, got HTTP %d", statusCode)
	}
	if oversized || len(responseBody) != 0 {
		return responseErrorf("invalid append events response: HTTP 204 must not include a response body")
	}
	return nil
}

func (client *transport) perform(ctx context.Context, method, endpoint string, query url.Values, token, idempotencyKey string, request any) (int, []byte, bool, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil, false, errors.New("bearer token must not be empty")
	}

	var body io.Reader
	if request != nil {
		encoded, err := json.Marshal(request)
		if err != nil {
			return 0, nil, false, fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}

	endpointURL := *client.baseURL
	endpointURL.Path += "/" + endpoint
	endpointURL.RawPath = ""
	endpointURL.RawQuery = query.Encode()
	httpRequest, err := http.NewRequestWithContext(ctx, method, endpointURL.String(), body)
	if err != nil {
		return 0, nil, false, fmt.Errorf("create request: %w", err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	if request != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		httpRequest.Header.Set("Idempotency-Key", idempotencyKey)
	}

	httpResponse, err := client.httpClient.Do(httpRequest)
	if err != nil {
		return 0, nil, false, fmt.Errorf("perform request: %w", err)
	}
	defer httpResponse.Body.Close()

	responseBody, oversized, err := readBounded(httpResponse.Body, client.maxResponseBytes)
	if err != nil {
		return 0, nil, false, err
	}
	if httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices {
		return 0, nil, false, decodeAPIError(httpResponse.StatusCode, httpResponse.Header, responseBody)
	}
	return httpResponse.StatusCode, responseBody, oversized, nil
}

func readBounded(reader io.Reader, limit int64) ([]byte, bool, error) {
	if limit <= 0 {
		limit = defaultMaxResponseBytes
	}
	value, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, false, fmt.Errorf("read response: %w", err)
	}
	if int64(len(value)) > limit {
		return nil, true, nil
	}
	return value, false, nil
}

func rejectDuplicateJSONMembersOnly(value []byte) error {
	err := protocol.RejectDuplicateJSONMembers(value)
	if err == nil || !strings.Contains(err.Error(), "duplicate JSON object member") {
		return nil
	}
	return err
}

// responseDecodeLevel selects a Control response decode's strictness.
type responseDecodeLevel int

const (
	responseDecodeLegacy responseDecodeLevel = iota
	responseDecodeTyped
	responseDecodeSchema
	responseDecodeLevelCount
)

// Counts response decodes per level so a routing test can observe a path that
// bypasses decodeResponseJSON or runs at the wrong level.
var responseDecodeCalls [responseDecodeLevelCount]atomic.Int64

// decodeResponseJSON is the single entry for Control response bodies; envelope
// is read only at responseDecodeSchema.
func decodeResponseJSON(level responseDecodeLevel, envelope contracts.Envelope, value []byte, target any) error {
	switch level {
	case responseDecodeSchema:
		responseDecodeCalls[level].Add(1)
		return contracts.DecodeSchema(envelope, value, target)
	case responseDecodeTyped:
		responseDecodeCalls[level].Add(1)
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(target); err != nil {
			return err
		}
		if err := requireSingleJSONValue(decoder); err != nil {
			return err
		}
		// Duplicate members are rejected only after the value parsed, preserving every
		// pre-existing rejection message and precedence at every depth.
		return protocol.RejectDuplicateJSONMembers(value)
	case responseDecodeLegacy:
		responseDecodeCalls[level].Add(1)
		if err := rejectDuplicateJSONMembersOnly(value); err != nil {
			return err
		}
		decoder := json.NewDecoder(bytes.NewReader(value))
		if err := decoder.Decode(target); err != nil {
			return err
		}
		return requireSingleJSONValue(decoder)
	default:
		return fmt.Errorf("unknown response decode level %d", level)
	}
}

func requireSingleJSONValue(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("response must contain one JSON value")
		}
		return err
	}
	return nil
}

func decodeAPIError(statusCode int, header http.Header, body []byte) error {
	retryDelay, retryAfterSet := retryAfter(header.Get("Retry-After"))
	apiError := &APIError{
		StatusCode:    statusCode,
		Code:          errorCodeForStatus(statusCode),
		RetryAfter:    retryDelay,
		retryAfterSet: retryAfterSet,
	}
	var envelope struct {
		Error struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
			Detail  json.RawMessage `json:"detail"`
		} `json:"error"`
	}
	if err := decodeResponseJSON(responseDecodeLegacy, "", body, &envelope); err == nil {
		if envelope.Error.Code != "" {
			apiError.Code = ErrorCode(envelope.Error.Code)
		}
		apiError.Message = envelope.Error.Message
		apiError.Details = append(apiError.Details, envelope.Error.Details...)
		if len(apiError.Details) == 0 {
			apiError.Details = append(apiError.Details, envelope.Error.Detail...)
		}
		if apiError.Code == IdempotencyConflict {
			if details, err := decodeEvidenceBatchConflictDetails(apiError.Details); err != nil {
				apiError.detailsDecodeErr = err
			} else {
				apiError.EvidenceBatchConflictDetails = details
			}
		}
	}
	return apiError
}

func decodeEvidenceBatchConflictDetails(data json.RawMessage) (*contracts.SymmetryEvidenceBatchConflictDetailsV1, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, nil
	}
	if _, present := fields["items"]; !present {
		return nil, nil
	}
	var details contracts.SymmetryEvidenceBatchConflictDetailsV1
	if err := decodeResponseJSON(responseDecodeSchema, contracts.EnvelopeEvidenceBatchConflictDetails, trimmed, &details); err != nil {
		return nil, err
	}
	return &details, nil
}

func errorCodeForStatus(statusCode int) ErrorCode {
	switch statusCode {
	case http.StatusBadRequest:
		return InvalidRequest
	case http.StatusUnauthorized:
		return Unauthenticated
	case http.StatusForbidden:
		return Forbidden
	case http.StatusNotFound:
		return NotFound
	case http.StatusConflict:
		return StateConflict
	case http.StatusGone:
		return AssignmentExpired
	case http.StatusUnprocessableEntity:
		return InvalidTransition
	case http.StatusTooManyRequests:
		return RateLimited
	case http.StatusServiceUnavailable:
		return ServiceUnavailable
	default:
		return UnexpectedHTTPStatus
	}
}

func retryAfter(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > int64(1<<63-1)/int64(time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	if date, err := http.ParseTime(value); err == nil {
		remaining := time.Until(date)
		if remaining < 0 {
			remaining = 0
		}
		return remaining, true
	}
	return 0, false
}

func validatePathID(field, value string) error {
	if value == "" || value == "." || value == ".." {
		return fmt.Errorf("%s must be a non-empty safe path segment", field)
	}
	for _, character := range value {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || character == '-' || character == '_' || character == '.' {
			continue
		}
		return fmt.Errorf("%s must be a non-empty safe path segment", field)
	}
	return nil
}
