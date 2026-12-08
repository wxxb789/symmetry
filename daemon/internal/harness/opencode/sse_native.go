package opencode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
)

func requiredFiniteNumber(object map[string]json.RawMessage, name string) (float64, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value json.Number
	if err := decoder.Decode(&value); err != nil {
		return 0, false
	}
	if _, err := decoder.Token(); err == nil {
		return 0, false
	}
	number, err := value.Float64()
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	return number, true
}

func optionalFiniteNumber(object map[string]json.RawMessage, name string) (*float64, error) {
	if _, ok := object[name]; !ok {
		return nil, nil
	}
	value, ok := requiredFiniteNumber(object, name)
	if !ok {
		return nil, fmt.Errorf("%w: field %q must be finite", ErrMalformedEvent, name)
	}
	return &value, nil
}

func requiredStringArray(object map[string]json.RawMessage, name string) ([]string, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, false
	}
	result := make([]string, 0, len(values))
	for _, item := range values {
		if bytes.Equal(bytes.TrimSpace(item), []byte("null")) {
			return nil, false
		}
		var value string
		if err := json.Unmarshal(item, &value); err != nil {
			return nil, false
		}
		result = append(result, value)
	}
	return result, true
}

func optionalStringArray(object map[string]json.RawMessage, name string) ([]string, error) {
	if _, ok := object[name]; !ok {
		return nil, nil
	}
	values, ok := requiredStringArray(object, name)
	if !ok {
		return nil, fmt.Errorf("%w: field %q must be an array of strings", ErrMalformedEvent, name)
	}
	return values, nil
}

func optionalStringMap(object map[string]json.RawMessage, name string) (map[string]string, error) {
	if _, ok := object[name]; !ok {
		return nil, nil
	}
	value, err := strictEventObject(object[name])
	if err != nil {
		return nil, fmt.Errorf("%w: field %q must be an object", ErrMalformedEvent, name)
	}
	result := make(map[string]string, len(value))
	for key, raw := range value {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, fmt.Errorf("%w: field %q must contain strings", ErrMalformedEvent, name)
		}
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, fmt.Errorf("%w: field %q must contain strings", ErrMalformedEvent, name)
		}
		result[key] = text
	}
	return result, nil
}

func requiredRawObject(object map[string]json.RawMessage, name string) (map[string]json.RawMessage, bool) {
	raw, ok := object[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, false
	}
	value, err := strictObject(raw)
	if err != nil {
		return nil, false
	}
	for _, child := range value {
		if err := validateJSONValue(child); err != nil {
			return nil, false
		}
	}
	return value, true
}

func optionalRawValue(object map[string]json.RawMessage, name string) (json.RawMessage, error) {
	raw, ok := object[name]
	if !ok {
		return nil, nil
	}
	if err := validateJSONValue(raw); err != nil {
		return nil, fmt.Errorf("%w: field %q must contain valid JSON", ErrMalformedEvent, name)
	}
	return append(json.RawMessage(nil), raw...), nil
}

func decodeSessionStepIdentity(data map[string]json.RawMessage) (sessionID, assistantMessageID string, timestamp int64, err error) {
	var ok bool
	if timestamp, ok = requiredPositiveInt64(data, "timestamp"); !ok {
		return "", "", 0, fmt.Errorf("%w: timestamp", ErrMalformedEvent)
	}
	if sessionID, ok = requiredString(data, "sessionID"); !ok || !isID(sessionID, "ses_") {
		return "", "", 0, fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	if assistantMessageID, ok = requiredString(data, "assistantMessageID"); !ok || !isID(assistantMessageID, "msg_") {
		return "", "", 0, fmt.Errorf("%w: assistantMessageID", ErrMalformedEvent)
	}
	return sessionID, assistantMessageID, timestamp, nil
}

func decodeToolBase(data map[string]json.RawMessage) (sessionID, assistantMessageID, callID string, timestamp int64, err error) {
	sessionID, assistantMessageID, timestamp, err = decodeSessionStepIdentity(data)
	if err != nil {
		return "", "", "", 0, err
	}
	callID, ok := requiredString(data, "callID")
	if !ok {
		return "", "", "", 0, fmt.Errorf("%w: callID", ErrMalformedEvent)
	}
	return sessionID, assistantMessageID, callID, timestamp, nil
}

func decodePromptAdmitted(event Event, data map[string]json.RawMessage) (PromptAdmittedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "messageID", "prompt", "delivery"); err != nil {
		return PromptAdmittedEvent{}, err
	}
	decoded := PromptAdmittedEvent{Event: event}
	var ok bool
	if decoded.Timestamp, ok = requiredPositiveInt64(data, "timestamp"); !ok {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: timestamp", ErrMalformedEvent)
	}
	if decoded.SessionID, ok = requiredString(data, "sessionID"); !ok || !isID(decoded.SessionID, "ses_") {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	if decoded.MessageID, ok = requiredString(data, "messageID"); !ok || !isID(decoded.MessageID, "msg_") {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: messageID", ErrMalformedEvent)
	}
	if decoded.Delivery, ok = requiredString(data, "delivery"); !ok || (decoded.Delivery != "steer" && decoded.Delivery != "queue") {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: delivery", ErrMalformedEvent)
	}
	prompt, err := strictEventObject(data["prompt"])
	if err != nil {
		return PromptAdmittedEvent{}, err
	}
	if err := rejectUnknownFields(prompt, "text", "files", "agents"); err != nil {
		return PromptAdmittedEvent{}, err
	}
	if decoded.Text, ok = requiredString(prompt, "text"); !ok {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: prompt.text", ErrMalformedEvent)
	}
	if err := validatePromptAttachments(prompt); err != nil {
		return PromptAdmittedEvent{}, err
	}
	return decoded, nil
}

func validatePromptAttachments(prompt map[string]json.RawMessage) error {
	for _, name := range []string{"files", "agents"} {
		raw, ok := prompt[name]
		if !ok {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("%w: prompt.%s must be an array", ErrMalformedEvent, name)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return fmt.Errorf("%w: prompt.%s", ErrMalformedEvent, name)
		}
		for _, item := range items {
			value, err := strictEventObject(item)
			if err != nil {
				return err
			}
			if name == "files" {
				if err := rejectUnknownFields(value, "uri", "mime", "name", "description", "source"); err != nil {
					return err
				}
				for _, field := range []string{"uri", "mime"} {
					if _, ok := requiredString(value, field); !ok {
						return fmt.Errorf("%w: prompt.files.%s", ErrMalformedEvent, field)
					}
				}
				for _, field := range []string{"name", "description"} {
					if _, err := optionalString(value, field); err != nil {
						return err
					}
				}
			} else {
				if err := rejectUnknownFields(value, "name", "source"); err != nil {
					return err
				}
				if _, ok := requiredString(value, "name"); !ok {
					return fmt.Errorf("%w: prompt.agents.name", ErrMalformedEvent)
				}
			}
			if source, ok := value["source"]; ok {
				sourceObject, err := strictEventObject(source)
				if err != nil {
					return err
				}
				if err := rejectUnknownFields(sourceObject, "start", "end", "text"); err != nil {
					return err
				}
				if _, ok := requiredNonNegativeInt(sourceObject, "start"); !ok {
					return fmt.Errorf("%w: source.start", ErrMalformedEvent)
				}
				if _, ok := requiredNonNegativeInt(sourceObject, "end"); !ok {
					return fmt.Errorf("%w: source.end", ErrMalformedEvent)
				}
				if _, ok := requiredString(sourceObject, "text"); !ok {
					return fmt.Errorf("%w: source.text", ErrMalformedEvent)
				}
			}
		}
	}
	return nil
}

func decodeModelRef(raw json.RawMessage) (NativeModelRef, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return NativeModelRef{}, err
	}
	if err := rejectUnknownFields(object, "id", "providerID", "variant"); err != nil {
		return NativeModelRef{}, err
	}
	id, ok := requiredString(object, "id")
	if !ok {
		return NativeModelRef{}, fmt.Errorf("%w: model.id", ErrMalformedEvent)
	}
	providerID, ok := requiredString(object, "providerID")
	if !ok {
		return NativeModelRef{}, fmt.Errorf("%w: model.providerID", ErrMalformedEvent)
	}
	variant, err := optionalString(object, "variant")
	if err != nil {
		return NativeModelRef{}, err
	}
	return NativeModelRef{ID: id, ProviderID: providerID, Variant: variant}, nil
}

func decodeStepStarted(event Event, data map[string]json.RawMessage) (NativeStepStartedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "agent", "model", "snapshot"); err != nil {
		return NativeStepStartedEvent{}, err
	}
	sessionID, assistantMessageID, timestamp, err := decodeSessionStepIdentity(data)
	if err != nil {
		return NativeStepStartedEvent{}, err
	}
	decoded := NativeStepStartedEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, Timestamp: timestamp}
	var ok bool
	if decoded.Agent, ok = requiredString(data, "agent"); !ok {
		return NativeStepStartedEvent{}, fmt.Errorf("%w: agent", ErrMalformedEvent)
	}
	modelRaw, exists := data["model"]
	if !exists {
		return NativeStepStartedEvent{}, fmt.Errorf("%w: model", ErrMalformedEvent)
	}
	model, err := decodeModelRef(modelRaw)
	if err != nil {
		return NativeStepStartedEvent{}, err
	}
	decoded.Model = model
	decoded.Snapshot, err = optionalString(data, "snapshot")
	if err != nil {
		return NativeStepStartedEvent{}, err
	}
	return decoded, nil
}

func decodeTokenUsage(raw json.RawMessage) (NativeTokenUsage, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return NativeTokenUsage{}, err
	}
	if err := rejectUnknownFields(object, "input", "output", "reasoning", "cache"); err != nil {
		return NativeTokenUsage{}, err
	}
	input, ok := requiredFiniteNumber(object, "input")
	if !ok {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.input", ErrMalformedEvent)
	}
	output, ok := requiredFiniteNumber(object, "output")
	if !ok {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.output", ErrMalformedEvent)
	}
	reasoning, ok := requiredFiniteNumber(object, "reasoning")
	if !ok {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.reasoning", ErrMalformedEvent)
	}
	cacheRaw, exists := object["cache"]
	if !exists {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.cache", ErrMalformedEvent)
	}
	cacheObject, err := strictEventObject(cacheRaw)
	if err != nil {
		return NativeTokenUsage{}, err
	}
	if err := rejectUnknownFields(cacheObject, "read", "write"); err != nil {
		return NativeTokenUsage{}, err
	}
	read, ok := requiredFiniteNumber(cacheObject, "read")
	if !ok {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.cache.read", ErrMalformedEvent)
	}
	write, ok := requiredFiniteNumber(cacheObject, "write")
	if !ok {
		return NativeTokenUsage{}, fmt.Errorf("%w: tokens.cache.write", ErrMalformedEvent)
	}
	return NativeTokenUsage{Input: input, Output: output, Reasoning: reasoning, Cache: NativeCacheUsage{Read: read, Write: write}}, nil
}

func decodeStepEnded(event Event, data map[string]json.RawMessage) (NativeStepEndedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "finish", "cost", "tokens", "snapshot", "files"); err != nil {
		return NativeStepEndedEvent{}, err
	}
	sessionID, assistantMessageID, timestamp, err := decodeSessionStepIdentity(data)
	if err != nil {
		return NativeStepEndedEvent{}, err
	}
	decoded := NativeStepEndedEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, Timestamp: timestamp}
	var ok bool
	if decoded.Finish, ok = requiredString(data, "finish"); !ok {
		return NativeStepEndedEvent{}, fmt.Errorf("%w: finish", ErrMalformedEvent)
	}
	if decoded.Cost, ok = requiredFiniteNumber(data, "cost"); !ok {
		return NativeStepEndedEvent{}, fmt.Errorf("%w: cost", ErrMalformedEvent)
	}
	tokensRaw, exists := data["tokens"]
	if !exists {
		return NativeStepEndedEvent{}, fmt.Errorf("%w: tokens", ErrMalformedEvent)
	}
	tokens, err := decodeTokenUsage(tokensRaw)
	if err != nil {
		return NativeStepEndedEvent{}, err
	}
	decoded.Tokens = tokens
	decoded.Snapshot, err = optionalString(data, "snapshot")
	if err != nil {
		return NativeStepEndedEvent{}, err
	}
	decoded.Files, err = optionalStringArray(data, "files")
	if err != nil {
		return NativeStepEndedEvent{}, err
	}
	return decoded, nil
}

func decodeUnknownError(raw json.RawMessage) (NativeUnknownError, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return NativeUnknownError{}, err
	}
	if err := rejectUnknownFields(object, "type", "message"); err != nil {
		return NativeUnknownError{}, err
	}
	errorType, ok := requiredString(object, "type")
	if !ok || errorType != "unknown" {
		return NativeUnknownError{}, fmt.Errorf("%w: error.type", ErrMalformedEvent)
	}
	message, ok := requiredString(object, "message")
	if !ok {
		return NativeUnknownError{}, fmt.Errorf("%w: error.message", ErrMalformedEvent)
	}
	return NativeUnknownError{Type: errorType, Message: message}, nil
}

func decodeStepFailed(event Event, data map[string]json.RawMessage) (NativeStepFailedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "error"); err != nil {
		return NativeStepFailedEvent{}, err
	}
	sessionID, assistantMessageID, timestamp, err := decodeSessionStepIdentity(data)
	if err != nil {
		return NativeStepFailedEvent{}, err
	}
	decoded := NativeStepFailedEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, Timestamp: timestamp}
	errorRaw, exists := data["error"]
	if !exists {
		return NativeStepFailedEvent{}, fmt.Errorf("%w: error", ErrMalformedEvent)
	}
	nativeError, err := decodeUnknownError(errorRaw)
	if err != nil {
		return NativeStepFailedEvent{}, err
	}
	decoded.Error = nativeError
	return decoded, nil
}

func decodeTextEnded(event Event, data map[string]json.RawMessage) (NativeTextEndedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "textID", "text"); err != nil {
		return NativeTextEndedEvent{}, err
	}
	sessionID, assistantMessageID, timestamp, err := decodeSessionStepIdentity(data)
	if err != nil {
		return NativeTextEndedEvent{}, err
	}
	decoded := NativeTextEndedEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, Timestamp: timestamp}
	var ok bool
	if decoded.TextID, ok = requiredString(data, "textID"); !ok {
		return NativeTextEndedEvent{}, fmt.Errorf("%w: textID", ErrMalformedEvent)
	}
	if decoded.Text, ok = requiredStringAllowEmpty(data, "text"); !ok {
		return NativeTextEndedEvent{}, fmt.Errorf("%w: text", ErrMalformedEvent)
	}
	return decoded, nil
}

func decodeProviderExecution(raw json.RawMessage) (NativeProviderExecution, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return NativeProviderExecution{}, err
	}
	if err := rejectUnknownFields(object, "executed", "metadata"); err != nil {
		return NativeProviderExecution{}, err
	}
	executed, ok := requiredBool(object, "executed")
	if !ok {
		return NativeProviderExecution{}, fmt.Errorf("%w: provider.executed", ErrMalformedEvent)
	}
	metadata, err := decodeProviderMetadata(object, "metadata")
	if err != nil {
		return NativeProviderExecution{}, err
	}
	return NativeProviderExecution{Executed: executed, Metadata: metadata}, nil
}

func decodeProviderMetadata(object map[string]json.RawMessage, name string) (map[string]map[string]json.RawMessage, error) {
	raw, exists := object[name]
	if !exists {
		return nil, nil
	}
	metadata, err := strictEventObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: provider.%s", ErrMalformedEvent, name)
	}
	result := make(map[string]map[string]json.RawMessage, len(metadata))
	for provider, providerRaw := range metadata {
		values, err := strictEventObject(providerRaw)
		if err != nil {
			return nil, fmt.Errorf("%w: provider.%s.%s", ErrMalformedEvent, name, provider)
		}
		for _, value := range values {
			if err := validateJSONValue(value); err != nil {
				return nil, fmt.Errorf("%w: provider metadata", ErrMalformedEvent)
			}
		}
		result[provider] = values
	}
	return result, nil
}

func decodeToolCalled(event Event, data map[string]json.RawMessage) (NativeToolCalledEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "callID", "tool", "input", "provider"); err != nil {
		return NativeToolCalledEvent{}, err
	}
	sessionID, assistantMessageID, callID, timestamp, err := decodeToolBase(data)
	if err != nil {
		return NativeToolCalledEvent{}, err
	}
	tool, ok := requiredString(data, "tool")
	if !ok {
		return NativeToolCalledEvent{}, fmt.Errorf("%w: tool", ErrMalformedEvent)
	}
	input, ok := requiredRawObject(data, "input")
	if !ok {
		return NativeToolCalledEvent{}, fmt.Errorf("%w: input", ErrMalformedEvent)
	}
	providerRaw, exists := data["provider"]
	if !exists {
		return NativeToolCalledEvent{}, fmt.Errorf("%w: provider", ErrMalformedEvent)
	}
	provider, err := decodeProviderExecution(providerRaw)
	if err != nil {
		return NativeToolCalledEvent{}, err
	}
	return NativeToolCalledEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, CallID: callID, Tool: tool, Input: input, Provider: provider, Timestamp: timestamp}, nil
}

func decodeToolContent(raw json.RawMessage) ([]json.RawMessage, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("%w: content array", ErrMalformedEvent)
	}
	var values []json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("%w: content array", ErrMalformedEvent)
	}
	result := make([]json.RawMessage, 0, len(values))
	for _, item := range values {
		object, err := strictEventObject(item)
		if err != nil {
			return nil, err
		}
		typeName, ok := requiredString(object, "type")
		if !ok {
			return nil, fmt.Errorf("%w: content.type", ErrMalformedEvent)
		}
		switch typeName {
		case "text":
			if err := rejectUnknownFields(object, "type", "text"); err != nil {
				return nil, err
			}
			if _, ok := requiredString(object, "text"); !ok {
				return nil, fmt.Errorf("%w: content.text", ErrMalformedEvent)
			}
		case "file":
			if err := rejectUnknownFields(object, "type", "uri", "mime", "name"); err != nil {
				return nil, err
			}
			for _, field := range []string{"uri", "mime"} {
				if _, ok := requiredString(object, field); !ok {
					return nil, fmt.Errorf("%w: content.%s", ErrMalformedEvent, field)
				}
			}
			if _, err := optionalString(object, "name"); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: unsupported content type %q", ErrMalformedEvent, typeName)
		}
		result = append(result, append(json.RawMessage(nil), item...))
	}
	return result, nil
}

func decodeToolSuccess(event Event, data map[string]json.RawMessage) (NativeToolSuccessEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "callID", "structured", "content", "outputPaths", "result", "provider"); err != nil {
		return NativeToolSuccessEvent{}, err
	}
	sessionID, assistantMessageID, callID, timestamp, err := decodeToolBase(data)
	if err != nil {
		return NativeToolSuccessEvent{}, err
	}
	structured, ok := requiredRawObject(data, "structured")
	if !ok {
		return NativeToolSuccessEvent{}, fmt.Errorf("%w: structured", ErrMalformedEvent)
	}
	contentRaw, exists := data["content"]
	if !exists {
		return NativeToolSuccessEvent{}, fmt.Errorf("%w: content", ErrMalformedEvent)
	}
	content, err := decodeToolContent(contentRaw)
	if err != nil {
		return NativeToolSuccessEvent{}, err
	}
	outputPaths, err := optionalStringArray(data, "outputPaths")
	if err != nil {
		return NativeToolSuccessEvent{}, err
	}
	result, err := optionalRawValue(data, "result")
	if err != nil {
		return NativeToolSuccessEvent{}, err
	}
	providerRaw, exists := data["provider"]
	if !exists {
		return NativeToolSuccessEvent{}, fmt.Errorf("%w: provider", ErrMalformedEvent)
	}
	provider, err := decodeProviderExecution(providerRaw)
	if err != nil {
		return NativeToolSuccessEvent{}, err
	}
	return NativeToolSuccessEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, CallID: callID, Structured: structured, Content: content, OutputPaths: outputPaths, Result: result, Provider: provider, Timestamp: timestamp}, nil
}

func decodeToolFailed(event Event, data map[string]json.RawMessage) (NativeToolFailedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "assistantMessageID", "callID", "error", "result", "provider"); err != nil {
		return NativeToolFailedEvent{}, err
	}
	sessionID, assistantMessageID, callID, timestamp, err := decodeToolBase(data)
	if err != nil {
		return NativeToolFailedEvent{}, err
	}
	errorRaw, exists := data["error"]
	if !exists {
		return NativeToolFailedEvent{}, fmt.Errorf("%w: error", ErrMalformedEvent)
	}
	nativeError, err := decodeUnknownError(errorRaw)
	if err != nil {
		return NativeToolFailedEvent{}, err
	}
	result, err := optionalRawValue(data, "result")
	if err != nil {
		return NativeToolFailedEvent{}, err
	}
	providerRaw, exists := data["provider"]
	if !exists {
		return NativeToolFailedEvent{}, fmt.Errorf("%w: provider", ErrMalformedEvent)
	}
	provider, err := decodeProviderExecution(providerRaw)
	if err != nil {
		return NativeToolFailedEvent{}, err
	}
	return NativeToolFailedEvent{Event: event, SessionID: sessionID, AssistantMessageID: assistantMessageID, CallID: callID, Error: nativeError, Result: result, Provider: provider, Timestamp: timestamp}, nil
}

func decodeRetryError(raw json.RawMessage) (NativeRetryError, error) {
	object, err := strictEventObject(raw)
	if err != nil {
		return NativeRetryError{}, err
	}
	if err := rejectUnknownFields(object, "message", "statusCode", "isRetryable", "responseHeaders", "responseBody", "metadata"); err != nil {
		return NativeRetryError{}, err
	}
	message, ok := requiredString(object, "message")
	if !ok {
		return NativeRetryError{}, fmt.Errorf("%w: error.message", ErrMalformedEvent)
	}
	statusCode, err := optionalFiniteNumber(object, "statusCode")
	if err != nil {
		return NativeRetryError{}, err
	}
	isRetryable, ok := requiredBool(object, "isRetryable")
	if !ok {
		return NativeRetryError{}, fmt.Errorf("%w: error.isRetryable", ErrMalformedEvent)
	}
	responseHeaders, err := optionalStringMap(object, "responseHeaders")
	if err != nil {
		return NativeRetryError{}, err
	}
	responseBody, err := optionalString(object, "responseBody")
	if err != nil {
		return NativeRetryError{}, err
	}
	metadata, err := optionalStringMap(object, "metadata")
	if err != nil {
		return NativeRetryError{}, err
	}
	return NativeRetryError{Message: message, StatusCode: statusCode, IsRetryable: isRetryable, ResponseHeaders: responseHeaders, ResponseBody: responseBody, Metadata: metadata}, nil
}

func decodeRetried(event Event, data map[string]json.RawMessage) (NativeRetriedEvent, error) {
	if err := rejectUnknownFields(data, "timestamp", "sessionID", "attempt", "error"); err != nil {
		return NativeRetriedEvent{}, err
	}
	decoded := NativeRetriedEvent{Event: event}
	var ok bool
	if decoded.Timestamp, ok = requiredPositiveInt64(data, "timestamp"); !ok {
		return NativeRetriedEvent{}, fmt.Errorf("%w: timestamp", ErrMalformedEvent)
	}
	if decoded.SessionID, ok = requiredString(data, "sessionID"); !ok || !isID(decoded.SessionID, "ses_") {
		return NativeRetriedEvent{}, fmt.Errorf("%w: sessionID", ErrMalformedEvent)
	}
	if decoded.Attempt, ok = requiredFiniteNumber(data, "attempt"); !ok {
		return NativeRetriedEvent{}, fmt.Errorf("%w: attempt", ErrMalformedEvent)
	}
	errorRaw, exists := data["error"]
	if !exists {
		return NativeRetriedEvent{}, fmt.Errorf("%w: error", ErrMalformedEvent)
	}
	retryError, err := decodeRetryError(errorRaw)
	if err != nil {
		return NativeRetriedEvent{}, err
	}
	decoded.Error = retryError
	return decoded, nil
}
