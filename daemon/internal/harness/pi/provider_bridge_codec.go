package pi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"unicode"
	"unicode/utf8"

	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

var allowedProviderBridgeOperations = map[string]struct{}{
	"resource.sync": {},
	"change.upsert": {},
	"change.update": {},
}

func (bridge *ProviderBridge) parseRequest(body []byte) (ProviderBridgeRequest, []byte, string, error) {
	if len(body) == 0 || !utf8.Valid(body) {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_empty_or_non_utf8")
		}
		return ProviderBridgeRequest{}, nil, "", errors.New("invalid request body")
	}
	if err := validateUniqueJSON(body); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_invalid_or_duplicate_json")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_invalid_field_map")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	if fields == nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_not_object")
		}
		return ProviderBridgeRequest{}, nil, "", errors.New("request must be an object")
	}
	allowed := map[string]struct{}{
		"resource_id": {},
		"operation":   {},
		"action_key":  {},
		"input":       {},
	}
	for field := range fields {
		if _, ok := allowed[field]; !ok {
			if bridge.diagnostics != nil {
				bridge.diagnostics.log("request_unknown_field")
			}
			return ProviderBridgeRequest{}, nil, "", errors.New("unknown request field")
		}
	}
	for field := range allowed {
		if _, ok := fields[field]; !ok {
			if bridge.diagnostics != nil {
				bridge.diagnostics.log("request_missing_field")
			}
			return ProviderBridgeRequest{}, nil, "", errors.New("missing request field")
		}
	}

	var wire struct {
		ResourceID string          `json:"resource_id"`
		Operation  string          `json:"operation"`
		ActionKey  string          `json:"action_key"`
		Input      json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_invalid_field_type")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	if err := validateBridgeString(wire.ResourceID, providerBridgeMaxResourceIDBytes, false); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_invalid_resource_id")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	if err := validateBridgeString(wire.ActionKey, providerBridgeMaxActionKeyBytes, false); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_invalid_action_key")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	if _, ok := allowedProviderBridgeOperations[wire.Operation]; !ok {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_unsupported_operation")
		}
		return ProviderBridgeRequest{}, nil, "", errors.New("operation is not supported")
	}
	operations, ok := bridge.grants[wire.ResourceID]
	if !ok {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_resource_not_granted")
		}
		return ProviderBridgeRequest{}, nil, "", errors.New("resource is not granted")
	}
	if _, ok := operations[wire.Operation]; !ok {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_operation_not_granted")
		}
		return ProviderBridgeRequest{}, nil, "", errors.New("operation is not granted")
	}
	if err := validateJSONObject(wire.Input); err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_input_not_object")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	if wire.Operation == "resource.sync" {
		var inputFields map[string]json.RawMessage
		if err := json.Unmarshal(wire.Input, &inputFields); err != nil || len(inputFields) != 0 {
			if bridge.diagnostics != nil {
				bridge.diagnostics.log("request_sync_input_not_empty")
			}
			return ProviderBridgeRequest{}, nil, "", errors.New("resource.sync input must be empty")
		}
	}

	canonical, err := protocol.CanonicalizeJSON(body)
	if err != nil {
		if bridge.diagnostics != nil {
			bridge.diagnostics.log("request_canonicalization_failed")
		}
		return ProviderBridgeRequest{}, nil, "", err
	}
	request := ProviderBridgeRequest{
		ResourceID: wire.ResourceID,
		Operation:  wire.Operation,
		ActionKey:  wire.ActionKey,
		Input:      append(json.RawMessage(nil), wire.Input...),
	}
	return request, canonical, deriveProviderBridgeActionID(bridge.runID, request), nil
}

func validateProviderBridgeOptions(options ProviderBridgeOptions) error {
	if validateBridgeString(options.RunID, providerBridgeMaxRunIDBytes, false) != nil ||
		options.Execute == nil || len(options.Grants) == 0 ||
		options.ExecutionTimeout < 0 || options.ExecutionTimeout > providerBridgeMaxExecutionTimeout {
		return errProviderBridgeInvalidOptions
	}
	seenResources := make(map[string]struct{}, len(options.Grants))
	for _, grant := range options.Grants {
		if validateProviderBridgeGrant(grant) != nil {
			return errProviderBridgeInvalidOptions
		}
		if _, duplicate := seenResources[grant.ResourceID]; duplicate || len(grant.Operations) == 0 {
			return errProviderBridgeInvalidOptions
		}
		seenResources[grant.ResourceID] = struct{}{}
	}
	return nil
}

func validateProviderBridgeGrant(grant protocol.ProviderGrant) error {
	if validateProviderBridgeUUID(grant.ResourceID) != nil {
		return errors.New("provider grant resource is not a UUID")
	}
	switch grant.Provider {
	case "github", "azure_devops":
	default:
		return errors.New("provider grant provider is unsupported")
	}
	switch grant.Kind {
	case "repository", "work_tracking", "ci":
	default:
		return errors.New("provider grant kind is unsupported")
	}
	if len(grant.Operations) == 0 {
		return errors.New("provider grant has no operations")
	}
	seenOperations := make(map[string]struct{}, len(grant.Operations))
	for _, operation := range grant.Operations {
		if _, supported := allowedProviderBridgeOperations[operation]; !supported {
			return errors.New("provider grant operation is unsupported")
		}
		if grant.Kind != "repository" && operation != "resource.sync" {
			return errors.New("provider grant kind does not allow operation")
		}
		if _, duplicate := seenOperations[operation]; duplicate {
			return errors.New("provider grant operation is duplicated")
		}
		seenOperations[operation] = struct{}{}
	}
	return nil
}

func validateProviderBridgeUUID(value string) error {
	if len(value) != 36 || !utf8.ValidString(value) {
		return errors.New("UUID is invalid")
	}
	for index, character := range value {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return errors.New("UUID is invalid")
			}
			continue
		}
		if character >= 'A' && character <= 'F' {
			return errors.New("UUID must use lowercase hexadecimal digits")
		}
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return errors.New("UUID is invalid")
		}
	}
	return nil
}

func validateBridgeString(value string, maxBytes int, allowEmpty bool) error {
	if !allowEmpty && value == "" {
		return errors.New("string is empty")
	}
	if len(value) > maxBytes || !utf8.ValidString(value) {
		return errors.New("string is invalid")
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return errors.New("string contains a control character")
		}
	}
	return nil
}

func validateJSONObject(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("JSON value must be an object")
	}
	if err := validateUniqueJSON(data); err != nil {
		return err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return errors.New("JSON value must be an object")
	}
	return nil
}

// validateUniqueJSON walks the entire JSON value so duplicate object keys are
// rejected before encoding/json or canonicalization can silently overwrite.
func validateUniqueJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := consumeProviderBridgeJSONValue(decoder); err != nil {
		return err
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err == nil && token != nil {
			return errors.New("JSON contains more than one value")
		}
		return errors.New("invalid trailing JSON")
	}
	return nil
}

func consumeProviderBridgeJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return errors.New("duplicate JSON object field")
			}
			seen[key] = struct{}{}
			if err := consumeProviderBridgeJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim('}') {
			return errors.New("unterminated JSON object")
		}
	case '[':
		for decoder.More() {
			if err := consumeProviderBridgeJSONValue(decoder); err != nil {
				return err
			}
		}
		end, err := decoder.Token()
		if err != nil || end != json.Delim(']') {
			return errors.New("unterminated JSON array")
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}

func deriveProviderBridgeActionID(runID string, request ProviderBridgeRequest) string {
	hash := sha256.New()
	for index, value := range []string{runID, request.ResourceID, request.Operation, request.ActionKey} {
		if index > 0 {
			_, _ = hash.Write([]byte{0})
		}
		_, _ = hash.Write([]byte(value))
	}
	digest := hash.Sum(nil)
	digest[6] = digest[6]&0x0f | 0x50
	digest[8] = digest[8]&0x3f | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(digest[0:4]),
		hex.EncodeToString(digest[4:6]),
		hex.EncodeToString(digest[6:8]),
		hex.EncodeToString(digest[8:10]),
		hex.EncodeToString(digest[10:16]),
	)
}

func normalizeProviderBridgeResponse(response ProviderBridgeResponse) ProviderBridgeResponse {
	if response.Outcome != ProviderBridgeOutcomeSucceeded && response.Outcome != ProviderBridgeOutcomeFailed && response.Outcome != ProviderBridgeOutcomeUnknown {
		return providerBridgeUnknownResponse("invalid_executor_response")
	}
	if response.Outcome == ProviderBridgeOutcomeSucceeded && response.FailureCode != "" {
		return providerBridgeUnknownResponse("invalid_executor_response")
	}
	if (response.Outcome == ProviderBridgeOutcomeFailed || response.Outcome == ProviderBridgeOutcomeUnknown) && response.FailureCode == "" {
		return providerBridgeUnknownResponse("invalid_executor_response")
	}
	if response.FailureCode != "" && validateBridgeString(response.FailureCode, providerBridgeMaxFailureCodeBytes, true) != nil {
		return providerBridgeUnknownResponse("invalid_executor_failure")
	}
	if len(response.Result) > providerBridgeMaxResponseBytes {
		return providerBridgeUnknownResponse("result_too_large")
	}
	if len(response.Result) > 0 && !json.Valid(response.Result) {
		return providerBridgeUnknownResponse("invalid_executor_result")
	}
	return cloneProviderBridgeResponse(response)
}

func providerBridgeUnknownResponse(code string) ProviderBridgeResponse {
	return ProviderBridgeResponse{Outcome: ProviderBridgeOutcomeUnknown, FailureCode: code}
}

func cloneProviderBridgeResponse(response ProviderBridgeResponse) ProviderBridgeResponse {
	response.Result = append(json.RawMessage(nil), response.Result...)
	return response
}
