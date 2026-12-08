package pi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/platform"
)

func (bridge *ProviderBridge) serveHTTP(response http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	diagnostic := bridge.diagnostics
	if diagnostic != nil {
		diagnostic.log("http_received")
	}
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("Content-Type", "application/json")

	if request.Method != http.MethodPost {
		if diagnostic != nil {
			diagnostic.log("http_method_not_allowed")
		}
		writeProviderBridgeError(response, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if request.URL == nil || request.URL.Path != providerBridgePath || request.URL.RawQuery != "" {
		if diagnostic != nil {
			diagnostic.log("http_route_not_found")
		}
		writeProviderBridgeError(response, http.StatusNotFound, "not_found")
		return
	}
	if _, present := request.Header["Authorization"]; present {
		if diagnostic != nil {
			diagnostic.log("http_authorization_not_supported")
		}
		writeProviderBridgeError(response, http.StatusBadRequest, "authorization_not_supported")
		return
	}
	contentTypes := request.Header.Values("Content-Type")
	contentType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if len(contentTypes) != 1 || err != nil || contentType != "application/json" {
		if diagnostic != nil {
			diagnostic.log("http_content_type_required")
		}
		writeProviderBridgeError(response, http.StatusUnsupportedMediaType, "content_type_required")
		return
	}

	if !bridge.authenticateHTTPRequest(response, request, diagnostic) {
		return
	}
	if err := bridge.verifyRequestPeer(ctx); err != nil {
		writeProviderBridgePeerError(response, diagnostic, err)
		return
	}
	if request.ContentLength > providerBridgeMaxBodyBytes {
		if diagnostic != nil {
			diagnostic.log("http_declared_body_too_large")
		}
		writeProviderBridgeError(response, http.StatusRequestEntityTooLarge, "body_too_large")
		return
	}

	request.Body = http.MaxBytesReader(response, request.Body, providerBridgeMaxBodyBytes)
	body, err := io.ReadAll(request.Body)
	if err != nil || len(body) > providerBridgeMaxBodyBytes {
		if diagnostic != nil {
			diagnostic.log("http_body_unreadable_or_too_large")
		}
		writeProviderBridgeError(response, http.StatusRequestEntityTooLarge, "body_too_large")
		return
	}
	parsed, canonical, actionID, err := bridge.parseRequest(body)
	if err != nil {
		writeProviderBridgeError(response, http.StatusBadRequest, "invalid_request")
		return
	}
	if diagnostic != nil {
		diagnostic.log("http_request_validated")
	}
	result, err := bridge.executeRequest(ctx, parsed, canonical, actionID)
	if err != nil {
		writeProviderBridgeDispatchError(response, diagnostic, err)
		return
	}
	writeProviderBridgeResponse(response, actionID, parsed.ActionKey, result)
}

func (bridge *ProviderBridge) authenticateHTTPRequest(response http.ResponseWriter, request *http.Request, diagnostic *providerBridgeDiagnostics) bool {
	bridge.mu.Lock()
	started := bridge.started && !bridge.closed
	nonce := bridge.nonce
	bridge.mu.Unlock()
	if !started {
		if diagnostic != nil {
			diagnostic.log("http_bridge_unavailable")
		}
		writeProviderBridgeError(response, http.StatusServiceUnavailable, "bridge_unavailable")
		return false
	}
	values := request.Header.Values(providerBridgeNonceHeader)
	if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(nonce)) != 1 {
		if diagnostic != nil {
			diagnostic.log("http_nonce_rejected")
		}
		writeProviderBridgeError(response, http.StatusUnauthorized, "invalid_bridge_nonce")
		return false
	}
	return true
}

func writeProviderBridgePeerError(response http.ResponseWriter, diagnostic *providerBridgeDiagnostics, err error) {
	if errors.Is(err, errProviderBridgePeerNotBound) {
		if diagnostic != nil {
			diagnostic.log("http_peer_not_bound")
		}
		writeProviderBridgeError(response, http.StatusServiceUnavailable, "bridge_peer_not_bound")
		return
	}
	if diagnostic != nil {
		stage, reason := "unknown", "unknown"
		switch {
		case errors.Is(err, errProviderBridgeClosed):
			stage, reason = "binding", "vanished"
		case errors.Is(err, errProviderBridgeConnectionUnavailable):
			stage, reason = "connection", "vanished"
		case errors.Is(err, errProviderBridgeLinuxV2PeerUnavailable):
			stage, reason = "capability", "unsupported"
		default:
			var failure *platform.TCPPeerVerificationError
			if errors.As(err, &failure) {
				stage, reason = failure.DiagnosticTokens()
			}
		}
		diagnostic.log("http_peer_not_authorized peer_stage=" + stage + " peer_reason=" + reason)
	}
	writeProviderBridgeError(response, http.StatusForbidden, "bridge_peer_not_authorized")
}

func writeProviderBridgeDispatchError(response http.ResponseWriter, diagnostic *providerBridgeDiagnostics, err error) {
	status := http.StatusInternalServerError
	code := "bridge_execution_failed"
	decision := "dispatch_failed"
	switch {
	case errors.Is(err, errProviderBridgeClosed) || errors.Is(err, errProviderBridgeNotStarted):
		status, code, decision = http.StatusServiceUnavailable, "bridge_unavailable", "dispatch_bridge_unavailable"
	case errors.Is(err, errProviderBridgeConflict):
		status, code, decision = http.StatusConflict, "idempotency_conflict", "dispatch_idempotency_conflict"
	case errors.Is(err, errProviderBridgeReplayCapacity):
		status, code, decision = http.StatusServiceUnavailable, "replay_capacity_exhausted", "dispatch_replay_capacity_exhausted"
	case errors.Is(err, errProviderBridgeExecutionCapacity):
		status, code, decision = http.StatusServiceUnavailable, "execution_capacity_exhausted", "dispatch_execution_capacity_exhausted"
	case errors.Is(err, errProviderBridgeReplayWaiterCapacity):
		status, code, decision = http.StatusServiceUnavailable, "replay_waiter_capacity_exhausted", "dispatch_replay_waiter_capacity_exhausted"
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		status, code, decision = http.StatusRequestTimeout, "request_canceled", "dispatch_request_canceled"
	}
	if diagnostic != nil {
		diagnostic.log(decision)
	}
	writeProviderBridgeError(response, status, code)
}

func (bridge *ProviderBridge) executeRequest(ctx context.Context, request ProviderBridgeRequest, canonical []byte, actionID string) (ProviderBridgeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ProviderBridgeResponse{}, err
	}
	bridge.mu.Lock()
	if bridge.closed {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeClosed
	}
	if !bridge.started {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeNotStarted
	}
	if bridge.lifetimeCtx.Err() != nil {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeClosed
	}
	if entry, ok := bridge.replay[request.ActionKey]; ok {
		return bridge.awaitReplayEntryAndUnlock(ctx, entry, canonical)
	}
	if len(bridge.replay) >= providerBridgeMaxReplayEntries {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeReplayCapacity
	}
	if bridge.activeExecutions >= providerBridgeMaxActiveExecutions {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeExecutionCapacity
	}
	entry := &providerBridgeReplayEntry{
		actionKey: request.ActionKey,
		canonical: append([]byte(nil), canonical...),
		done:      make(chan struct{}),
	}
	bridge.replay[request.ActionKey] = entry
	execute := bridge.execute
	lifetimeContext := bridge.lifetimeCtx
	executionTimeout := bridge.executionTimeout
	if bridge.activeExecutions == 0 {
		bridge.executionDone = make(chan struct{})
	}
	bridge.activeExecutions++
	bridge.mu.Unlock()

	if err := providerBridgePreDispatchError(ctx, lifetimeContext); err != nil {
		bridge.finishProviderBridgeExecution(entry, ProviderBridgeResponse{}, err)
		return ProviderBridgeResponse{}, err
	}
	result, executeErr := executeProviderBridgeAction(ctx, lifetimeContext, executionTimeout, execute, actionID, request, bridge.diagnostics)
	if executeErr == nil {
		result = normalizeProviderBridgeSerializedResponse(actionID, request.ActionKey, result)
	}
	bridge.finishProviderBridgeExecution(entry, result, executeErr)
	return result, executeErr
}

// awaitReplayEntryAndUnlock takes ownership of bridge.mu held by the caller and unlocks it on every return path.
func (bridge *ProviderBridge) awaitReplayEntryAndUnlock(ctx context.Context, entry *providerBridgeReplayEntry, canonical []byte) (ProviderBridgeResponse, error) {
	if !bytes.Equal(entry.canonical, canonical) {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeConflict
	}
	select {
	case <-entry.done:
		result := cloneProviderBridgeResponse(entry.response)
		entryErr := entry.err
		bridge.mu.Unlock()
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("dispatch_replayed_terminal")
		}
		if entryErr != nil {
			return ProviderBridgeResponse{}, entryErr
		}
		return result, nil
	default:
	}
	if bridge.replayWaiters >= providerBridgeMaxReplayWaiters {
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeReplayWaiterCapacity
	}
	bridge.replayWaiters++
	done := entry.done
	waitHook := bridge.onReplayWait
	lifetimeContext := bridge.lifetimeCtx
	bridge.mu.Unlock()
	if bridge.diagnostics != nil {
		bridge.diagnostics.log("dispatch_waiting_for_replay")
	}
	if waitHook != nil {
		waitHook()
	}
	select {
	case <-done:
		bridge.mu.Lock()
		result := cloneProviderBridgeResponse(entry.response)
		entryErr := entry.err
		bridge.replayWaiters--
		bridge.mu.Unlock()
		if entryErr != nil {
			return ProviderBridgeResponse{}, entryErr
		}
		return result, nil
	case <-ctx.Done():
		bridge.mu.Lock()
		bridge.replayWaiters--
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, ctx.Err()
	case <-lifetimeContext.Done():
		bridge.mu.Lock()
		bridge.replayWaiters--
		bridge.mu.Unlock()
		return ProviderBridgeResponse{}, errProviderBridgeClosed
	}
}

func providerBridgePreDispatchError(requestContext, lifetimeContext context.Context) error {
	if err := requestContext.Err(); err != nil {
		return err
	}
	if err := lifetimeContext.Err(); err != nil {
		return errProviderBridgeClosed
	}
	return nil
}

func (bridge *ProviderBridge) finishProviderBridgeExecution(entry *providerBridgeReplayEntry, response ProviderBridgeResponse, executionErr error) {
	bridge.mu.Lock()
	if executionErr != nil {
		if current, ok := bridge.replay[entry.actionKey]; ok && current == entry {
			delete(bridge.replay, entry.actionKey)
		}
	}
	entry.response = cloneProviderBridgeResponse(response)
	entry.err = executionErr
	close(entry.done)
	bridge.activeExecutions--
	if bridge.activeExecutions == 0 {
		close(bridge.executionDone)
		bridge.refreshProviderBridgeCloseResultLocked()
	}
	bridge.mu.Unlock()
}

func executeProviderBridgeAction(
	requestContext context.Context,
	lifetimeContext context.Context,
	executionTimeout time.Duration,
	execute ExecuteProviderAction,
	actionID string,
	request ProviderBridgeRequest,
	diagnostic *providerBridgeDiagnostics,
) (result ProviderBridgeResponse, executionErr error) {
	result = providerBridgeUnknownResponse("executor_error")
	if execute == nil {
		if diagnostic != nil {
			diagnostic.log("dispatch_no_executor")
		}
		return result, nil
	}
	if err := providerBridgePreDispatchError(requestContext, lifetimeContext); err != nil {
		return ProviderBridgeResponse{}, err
	}

	executionContext, cancel := context.WithTimeout(requestContext, executionTimeout)
	stopLifetimeCancellation := context.AfterFunc(lifetimeContext, cancel)
	defer func() {
		stopLifetimeCancellation()
		cancel()
		if recover() != nil {
			result = providerBridgeUnknownResponse("executor_panic")
		}
	}()
	if err := providerBridgePreDispatchError(requestContext, lifetimeContext); err != nil {
		return ProviderBridgeResponse{}, err
	}

	candidate, err := execute(executionContext, actionID, request)
	if executionContext.Err() != nil {
		if errors.Is(executionContext.Err(), context.DeadlineExceeded) {
			return providerBridgeUnknownResponse("execution_deadline_exceeded"), nil
		}
		return providerBridgeUnknownResponse("execution_canceled"), nil
	}
	if err != nil {
		return providerBridgeUnknownResponse("executor_error"), nil
	}
	return normalizeProviderBridgeResponse(candidate), nil
}

type providerBridgeHTTPResponse struct {
	ActionID    string                `json:"action_id"`
	ActionKey   string                `json:"action_key"`
	Outcome     ProviderBridgeOutcome `json:"outcome"`
	Result      json.RawMessage       `json:"result,omitempty"`
	FailureCode string                `json:"failure_code,omitempty"`
}

func normalizeProviderBridgeSerializedResponse(actionID, actionKey string, response ProviderBridgeResponse) ProviderBridgeResponse {
	serialized, err := marshalProviderBridgeResponse(actionID, actionKey, response)
	if err == nil && len(serialized) <= providerBridgeMaxResponseBytes {
		return cloneProviderBridgeResponse(response)
	}
	return providerBridgeUnknownResponse("result_too_large")
}

func marshalProviderBridgeResponse(actionID, actionKey string, response ProviderBridgeResponse) ([]byte, error) {
	serialized, err := json.Marshal(providerBridgeHTTPResponse{
		ActionID: actionID, ActionKey: actionKey, Outcome: response.Outcome, Result: response.Result, FailureCode: response.FailureCode,
	})
	if err != nil {
		return nil, err
	}
	return append(serialized, '\n'), nil
}

func writeProviderBridgeResponse(writer http.ResponseWriter, actionID, actionKey string, response ProviderBridgeResponse) {
	response = normalizeProviderBridgeSerializedResponse(actionID, actionKey, response)
	serialized, err := marshalProviderBridgeResponse(actionID, actionKey, response)
	if err != nil || len(serialized) > providerBridgeMaxResponseBytes {
		response = providerBridgeUnknownResponse("result_too_large")
		serialized, _ = marshalProviderBridgeResponse(actionID, actionKey, response)
	}
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(serialized)
}

func writeProviderBridgeError(writer http.ResponseWriter, status int, code string) {
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}{Error: struct {
		Code string `json:"code"`
	}{Code: code}})
}
