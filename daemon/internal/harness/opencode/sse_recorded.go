package opencode

import (
	"bytes"
	"encoding/json"
	"fmt"
)

func strictEventObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	object, err := strictObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: event object: %v", ErrMalformedEvent, err)
	}
	return object, nil
}

func isJSONObject(raw json.RawMessage) bool {
	_, err := strictObject(raw)
	return err == nil
}

func requiredStringAllowEmpty(object map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func requiredNonNegativeInt(object map[string]json.RawMessage, name string) (uint64, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	var value uint64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, false
	}
	return value, true
}

func rejectUnknownFields(object map[string]json.RawMessage, allowed ...string) error {
	set := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		set[name] = struct{}{}
	}
	for name := range object {
		if _, ok := set[name]; !ok {
			return fmt.Errorf("%w: unknown field %q", ErrMalformedEvent, name)
		}
	}
	return nil
}

func optionalString(object map[string]json.RawMessage, name string) (*string, error) {
	raw, ok := object[name]
	if !ok {
		return nil, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("%w: field %q cannot be null", ErrMalformedEvent, name)
	}
	value, ok := requiredString(object, name)
	if !ok {
		return nil, fmt.Errorf("%w: field %q must be a non-empty string", ErrMalformedEvent, name)
	}
	return &value, nil
}

func requiredBool(object map[string]json.RawMessage, name string) (bool, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, false
	}
	return value, true
}

// validateJSONValue is used for source fields whose values are intentionally
// opaque. Unlike json.Unmarshal into a map, it still rejects duplicate object
// keys recursively.
func validateJSONValue(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return ErrMalformedEvent
	}
	switch trimmed[0] {
	case '{':
		object, err := strictObject(trimmed)
		if err != nil {
			return err
		}
		for _, child := range object {
			if err := validateJSONValue(child); err != nil {
				return err
			}
		}
	case '[':
		var values []json.RawMessage
		if err := json.Unmarshal(trimmed, &values); err != nil {
			return err
		}
		for _, child := range values {
			if err := validateJSONValue(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// executionKind maps one recorded session.execution.* type to its decoded kind.
func executionKind(eventType string) SessionEventKind {
	switch eventType {
	case executionStartedEventType:
		return SessionEventExecutionStarted
	case executionSucceededEventType:
		return SessionEventExecutionSucceeded
	case executionFailedEventType:
		return SessionEventExecutionFailed
	default:
		return SessionEventExecutionInterrupted
	}
}

// executionOutcome maps one recorded session.execution.* terminal to the server's own
// outcome spelling; execution.started is not a terminal.
func executionOutcome(eventType string) (string, bool) {
	switch eventType {
	case executionSucceededEventType:
		return "succeeded", true
	case executionFailedEventType:
		return "failed", true
	case executionInterruptedEventType:
		return "interrupted", true
	default:
		return "", false
	}
}

// decodeExecutionEvent reads one recorded session.execution.* frame; the failed class
// records the upstream error object and the interrupted class a reason.
func decodeExecutionEvent(event Event, data map[string]json.RawMessage) (RecordedExecutionEvent, error) {
	decoded := RecordedExecutionEvent{Event: event}
	sessionID, ok := requiredString(data, "sessionID")
	if !ok || !isID(sessionID, "ses_") {
		return RecordedExecutionEvent{}, fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	decoded.SessionID = sessionID
	if raw, exists := data["error"]; exists {
		executionError, err := decodeExecutionError(raw)
		if err != nil {
			return RecordedExecutionEvent{}, err
		}
		decoded.Error = &executionError
	}
	if _, exists := data["reason"]; exists {
		reason, ok := requiredString(data, "reason")
		if !ok {
			return RecordedExecutionEvent{}, fmt.Errorf("%w: reason", ErrMalformedEvent)
		}
		decoded.Reason = &reason
	}
	return decoded, nil
}

// decodeExecutionError interprets only the recorded type/message pair; the upstream
// error object is open-ended, so its other keys are never read.
func decodeExecutionError(raw json.RawMessage) (RecordedExecutionError, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return RecordedExecutionError{}, err
	}
	errorType, ok := requiredString(object, "type")
	if !ok {
		return RecordedExecutionError{}, fmt.Errorf("%w: error.type", ErrMalformedEvent)
	}
	message, ok := requiredString(object, "message")
	if !ok {
		return RecordedExecutionError{}, fmt.Errorf("%w: error.message", ErrMalformedEvent)
	}
	return RecordedExecutionError{Type: errorType, Message: message}, nil
}

// decodeRecordedInboxEnqueued reads the recorded prompt-admission frame; the item's
// text is validated but never retained.
func decodeRecordedInboxEnqueued(event Event, data map[string]json.RawMessage) (RecordedInboxEnqueuedEvent, error) {
	decoded := RecordedInboxEnqueuedEvent{Event: event}
	var ok bool
	if decoded.SessionID, ok = requiredString(data, "sessionID"); !ok || !isID(decoded.SessionID, "ses_") {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	if decoded.InboxID, ok = requiredString(data, "inboxID"); !ok || !isID(decoded.InboxID, "msg_") {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: inboxID", ErrMalformedEvent)
	}
	itemRaw, exists := data["item"]
	if !exists {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: item", ErrMalformedEvent)
	}
	item, err := strictEventObject(itemRaw)
	if err != nil {
		return RecordedInboxEnqueuedEvent{}, err
	}
	if itemType, ok := requiredString(item, "type"); !ok || itemType != "user" {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: item.type", ErrMalformedEvent)
	}
	if decoded.Delivery, ok = requiredString(item, "delivery"); !ok || (decoded.Delivery != "steer" && decoded.Delivery != "queue") {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: item.delivery", ErrMalformedEvent)
	}
	payloadRaw, exists := item["payload"]
	if !exists {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: item.payload", ErrMalformedEvent)
	}
	payload, err := strictEventObject(payloadRaw)
	if err != nil {
		return RecordedInboxEnqueuedEvent{}, err
	}
	if _, ok := requiredString(payload, "text"); !ok {
		return RecordedInboxEnqueuedEvent{}, fmt.Errorf("%w: item.payload.text", ErrMalformedEvent)
	}
	return decoded, nil
}

// recordedStepIdentity reads the identity fields every recorded session.step.* frame
// carries; unmodeled upstream keys are tolerated.
func recordedStepIdentity(data map[string]json.RawMessage) (sessionID, assistantMessageID string, err error) {
	var ok bool
	if sessionID, ok = requiredString(data, "sessionID"); !ok || !isID(sessionID, "ses_") {
		return "", "", fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	if assistantMessageID, ok = requiredString(data, "assistantMessageID"); !ok || !isID(assistantMessageID, "msg_") {
		return "", "", fmt.Errorf("%w: assistantMessageID", ErrMalformedEvent)
	}
	return sessionID, assistantMessageID, nil
}

func decodeRecordedStepStarted(event Event, data map[string]json.RawMessage) (RecordedStepStartedEvent, error) {
	decoded := RecordedStepStartedEvent{Event: event}
	sessionID, assistantMessageID, err := recordedStepIdentity(data)
	if err != nil {
		return RecordedStepStartedEvent{}, err
	}
	decoded.SessionID, decoded.AssistantMessageID = sessionID, assistantMessageID
	return decoded, nil
}

func decodeRecordedStepEnded(event Event, data map[string]json.RawMessage) (RecordedStepEndedEvent, error) {
	decoded := RecordedStepEndedEvent{Event: event}
	sessionID, assistantMessageID, err := recordedStepIdentity(data)
	if err != nil {
		return RecordedStepEndedEvent{}, err
	}
	decoded.SessionID, decoded.AssistantMessageID = sessionID, assistantMessageID
	var ok bool
	if decoded.Finish, ok = requiredString(data, "finish"); !ok {
		return RecordedStepEndedEvent{}, fmt.Errorf("%w: finish", ErrMalformedEvent)
	}
	return decoded, nil
}

func decodeRecordedStepFailed(event Event, data map[string]json.RawMessage) (RecordedStepFailedEvent, error) {
	decoded := RecordedStepFailedEvent{Event: event}
	sessionID, assistantMessageID, err := recordedStepIdentity(data)
	if err != nil {
		return RecordedStepFailedEvent{}, err
	}
	decoded.SessionID, decoded.AssistantMessageID = sessionID, assistantMessageID
	errorRaw, exists := data["error"]
	if !exists {
		return RecordedStepFailedEvent{}, fmt.Errorf("%w: error", ErrMalformedEvent)
	}
	stepError, err := decodeExecutionError(errorRaw)
	if err != nil {
		return RecordedStepFailedEvent{}, err
	}
	decoded.Error = stepError
	return decoded, nil
}

func decodeRecordedToolCalled(event Event, data map[string]json.RawMessage) (RecordedToolCalledEvent, error) {
	decoded := RecordedToolCalledEvent{Event: event}
	sessionID, assistantMessageID, err := recordedStepIdentity(data)
	if err != nil {
		return RecordedToolCalledEvent{}, err
	}
	decoded.SessionID, decoded.AssistantMessageID = sessionID, assistantMessageID
	var ok bool
	if decoded.CallID, ok = requiredString(data, "id"); !ok {
		return RecordedToolCalledEvent{}, fmt.Errorf("%w: id", ErrMalformedEvent)
	}
	if decoded.Executed, ok = requiredBool(data, "executed"); !ok {
		return RecordedToolCalledEvent{}, fmt.Errorf("%w: executed", ErrMalformedEvent)
	}
	return decoded, nil
}

func decodeRecordedToolSuccess(event Event, data map[string]json.RawMessage) (RecordedToolSuccessEvent, error) {
	decoded := RecordedToolSuccessEvent{Event: event}
	sessionID, assistantMessageID, err := recordedStepIdentity(data)
	if err != nil {
		return RecordedToolSuccessEvent{}, err
	}
	decoded.SessionID, decoded.AssistantMessageID = sessionID, assistantMessageID
	var ok bool
	if decoded.CallID, ok = requiredString(data, "id"); !ok {
		return RecordedToolSuccessEvent{}, fmt.Errorf("%w: id", ErrMalformedEvent)
	}
	return decoded, nil
}
