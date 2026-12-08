package opencode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Decoder incrementally parses the small SSE subset emitted by OpenCode. It
// accepts comments and CRLF framing, but rejects fields whose meaning this
// private transport has not verified.
type Decoder struct {
	max      int
	line     []byte
	data     [][]byte
	frameLen int
	sequence uint64
	failed   error
}

// NewDecoder creates a bounded SSE decoder. Non-positive limits use one MiB.
func NewDecoder(maxFrameBytes int) *Decoder {
	if maxFrameBytes <= 0 {
		maxFrameBytes = defaultMaxFrameBytes
	}
	return &Decoder{max: maxFrameBytes}
}

// Feed accepts arbitrary byte chunks and returns every complete data frame.
func (decoder *Decoder) Feed(chunk []byte) ([]Frame, error) {
	if decoder == nil {
		return nil, fmt.Errorf("opencode SSE decoder is nil")
	}
	if decoder.failed != nil {
		return nil, decoder.failed
	}
	var frames []Frame
	for len(chunk) > 0 {
		lineEnd := bytes.IndexByte(chunk, '\n')
		if lineEnd < 0 {
			if len(decoder.line)+len(chunk) > decoder.max {
				return frames, decoder.fail(ErrFrameTooLarge)
			}
			decoder.line = append(decoder.line, chunk...)
			break
		}
		if len(decoder.line)+lineEnd > decoder.max {
			return frames, decoder.fail(ErrFrameTooLarge)
		}
		decoder.line = append(decoder.line, chunk[:lineEnd]...)
		chunk = chunk[lineEnd+1:]
		line := decoder.line
		decoder.line = nil
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		decoded, err := decoder.consumeLine(line)
		if err != nil {
			return frames, decoder.fail(err)
		}
		frames = append(frames, decoded...)
	}
	return frames, nil
}

// Close rejects an unterminated line. A complete final data field is dispatched
// at EOF, matching SSE's end-of-stream behavior even when its final blank line
// was omitted by the peer.
func (decoder *Decoder) Close() ([]Frame, error) {
	if decoder == nil {
		return nil, fmt.Errorf("opencode SSE decoder is nil")
	}
	if decoder.failed != nil {
		return nil, decoder.failed
	}
	if len(decoder.line) > 0 {
		return nil, decoder.fail(ErrIncompleteFrame)
	}
	if len(decoder.data) > 0 {
		return decoder.finishFrame(), nil
	}
	return nil, nil
}

func (decoder *Decoder) consumeLine(line []byte) ([]Frame, error) {
	if len(line) == 0 {
		if len(decoder.data) == 0 {
			decoder.frameLen = 0
			return nil, nil
		}
		return decoder.finishFrame(), nil
	}
	if len(line) > decoder.max || decoder.frameLen+len(line)+1 > decoder.max {
		return nil, ErrFrameTooLarge
	}
	decoder.frameLen += len(line) + 1
	if line[0] == ':' {
		return nil, nil
	}
	field, value, found := bytes.Cut(line, []byte(":"))
	if !found || !bytes.Equal(field, []byte("data")) {
		return nil, ErrInvalidSSEField
	}
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	decoder.data = append(decoder.data, append([]byte(nil), value...))
	return nil, nil
}

func (decoder *Decoder) finishFrame() []Frame {
	data := bytes.Join(decoder.data, []byte("\n"))
	decoder.data = nil
	decoder.frameLen = 0
	decoder.sequence++
	return []Frame{{Sequence: decoder.sequence, Data: append(json.RawMessage(nil), data...)}}
}

func (decoder *Decoder) fail(err error) error {
	decoder.line = nil
	decoder.data = nil
	decoder.frameLen = 0
	decoder.failed = err
	return err
}

// DecodeGlobalEvent recognizes only OpenCode's documented connection marker.
// Other global event types have no approved Symmetry meaning yet.
func DecodeGlobalEvent(frame Frame) (Event, error) {
	event, object, err := decodeEvent(frame)
	if err != nil {
		return Event{}, err
	}
	if event.Type != "server.connected" || event.Durable != nil {
		return Event{}, fmt.Errorf("%w: global type %q", ErrUnsupportedEvent, event.Type)
	}
	data, err := strictEventObject(object["data"])
	if err != nil {
		return Event{}, err
	}
	if len(data) != 0 {
		return Event{}, fmt.Errorf("%w: server.connected data must be empty", ErrMalformedEvent)
	}
	return event, nil
}

// DecodePromptAdmittedEvent recognizes the frozen 1.18.32 prompt-admission shape and
// rejects any other type; DecodeSessionEvent handles streams with later native events.
func DecodePromptAdmittedEvent(frame Frame) (PromptAdmittedEvent, error) {
	event, _, err := decodeEvent(frame)
	if err != nil {
		return PromptAdmittedEvent{}, err
	}
	if event.Type != promptAdmittedEventType || event.Durable == nil {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: session type %q", ErrUnsupportedEvent, event.Type)
	}
	decoded, err := DecodeSessionEvent(frame)
	if err != nil {
		return PromptAdmittedEvent{}, err
	}
	if decoded.Kind != SessionEventPromptAdmitted || decoded.PromptAdmitted == nil {
		return PromptAdmittedEvent{}, fmt.Errorf("%w: session type %q", ErrUnsupportedEvent, decoded.Type)
	}
	return *decoded.PromptAdmitted, nil
}

const (
	promptAdmittedEventType = "session.next.prompt.admitted"
	stepStartedEventType    = "session.next.step.started"
	stepEndedEventType      = "session.next.step.ended"
	stepFailedEventType     = "session.next.step.failed"
	textEndedEventType      = "session.next.text.ended"
	toolCalledEventType     = "session.next.tool.called"
	toolSuccessEventType    = "session.next.tool.success"
	toolFailedEventType     = "session.next.tool.failed"
	retriedEventType        = "session.next.retried"

	// Recorded 2.4.1 vocabulary; the 1.18.32 names above stay for the frozen 1.18.32
	// fixtures, the inline decode rows and the 1.18.32-pinned candidate witness.
	executionStartedEventType     = "session.execution.started"
	executionSucceededEventType   = "session.execution.succeeded"
	executionFailedEventType      = "session.execution.failed"
	executionInterruptedEventType = "session.execution.interrupted"
	inboxEnqueuedEventType        = "session.inbox.enqueued"
	recordedStepStartedEventType  = "session.step.started"
	recordedStepEndedEventType    = "session.step.ended"
	recordedStepFailedEventType   = "session.step.failed"
	recordedToolCalledEventType   = "session.tool.called"
	recordedToolSuccessEventType  = "session.tool.success"
)

// DecodeSessionEvent decodes the durable vocabulary recorded for the pinned 2.4.1
// bytes plus the frozen 1.18.32 shapes; unknown types return Kind SessionEventUnknown.
func DecodeSessionEvent(frame Frame) (DecodedSessionEvent, error) {
	event, object, err := decodeEvent(frame)
	if err != nil {
		return DecodedSessionEvent{}, err
	}
	if event.Durable == nil {
		return DecodedSessionEvent{}, fmt.Errorf("%w: session event %q has no durable cursor", ErrInvalidDurableCursor, event.Type)
	}
	if !strings.HasPrefix(event.Type, "session.") {
		return DecodedSessionEvent{}, fmt.Errorf("%w: session type %q", ErrUnsupportedEvent, event.Type)
	}
	data, err := strictEventObject(object["data"])
	if err != nil {
		return DecodedSessionEvent{}, err
	}
	sessionID, err := durableSessionIdentity(event, data)
	if err != nil {
		return DecodedSessionEvent{}, err
	}

	decoded := DecodedSessionEvent{Event: event, Kind: SessionEventUnknown, SessionID: sessionID}
	if expected, known := knownDurableEventVersion(event.Type); known {
		if event.Durable.Version != expected {
			return DecodedSessionEvent{}, fmt.Errorf("%w: %s expects version %d, got %d", ErrInvalidEventVersion, event.Type, expected, event.Durable.Version)
		}
	}

	switch event.Type {
	case promptAdmittedEventType:
		value, err := decodePromptAdmitted(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.PromptAdmitted = SessionEventPromptAdmitted, &value
	case stepStartedEventType:
		value, err := decodeStepStarted(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.StepStarted = SessionEventStepStarted, &value
	case stepEndedEventType:
		value, err := decodeStepEnded(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.StepEnded = SessionEventStepEnded, &value
	case stepFailedEventType:
		value, err := decodeStepFailed(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.StepFailed = SessionEventStepFailed, &value
	case textEndedEventType:
		value, err := decodeTextEnded(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.TextEnded = SessionEventTextEnded, &value
	case toolCalledEventType:
		value, err := decodeToolCalled(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.ToolCalled = SessionEventToolCalled, &value
	case toolSuccessEventType:
		value, err := decodeToolSuccess(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.ToolSuccess = SessionEventToolSuccess, &value
	case toolFailedEventType:
		value, err := decodeToolFailed(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.ToolFailed = SessionEventToolFailed, &value
	case retriedEventType:
		value, err := decodeRetried(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.Retried = SessionEventRetried, &value
	case executionStartedEventType, executionSucceededEventType, executionFailedEventType, executionInterruptedEventType:
		value, err := decodeExecutionEvent(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.Execution = executionKind(event.Type), &value
	case inboxEnqueuedEventType:
		value, err := decodeRecordedInboxEnqueued(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.InboxEnqueued = SessionEventInboxEnqueued, &value
	case recordedStepStartedEventType:
		value, err := decodeRecordedStepStarted(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.RecordedStepStarted = SessionEventRecordedStepStarted, &value
	case recordedStepEndedEventType:
		value, err := decodeRecordedStepEnded(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.RecordedStepEnded = SessionEventRecordedStepEnded, &value
	case recordedStepFailedEventType:
		value, err := decodeRecordedStepFailed(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.RecordedStepFailed = SessionEventRecordedStepFailed, &value
	case recordedToolCalledEventType:
		value, err := decodeRecordedToolCalled(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.RecordedToolCalled = SessionEventRecordedToolCalled, &value
	case recordedToolSuccessEventType:
		value, err := decodeRecordedToolSuccess(event, data)
		if err != nil {
			return DecodedSessionEvent{}, err
		}
		decoded.Kind, decoded.RecordedToolSuccess = SessionEventRecordedToolSuccess, &value
	default:
		// Unknown future events must still be valid JSON with no duplicate keys.
		// Their fields are intentionally not interpreted.
		if err := validateJSONValue(event.Data); err != nil {
			return DecodedSessionEvent{}, fmt.Errorf("%w: unknown event data: %v", ErrMalformedEvent, err)
		}
		if _, recorded := recordedUninterpretedEventTypes[event.Type]; recorded {
			decoded.Kind = SessionEventRecordedUninterpreted
		}
	}
	return decoded, nil
}

// durableSessionIdentity binds one durable session event to the session its own data and
// cursor name; the strict decoder and global-stream filter refuse disagreeing identity fields.
func durableSessionIdentity(event Event, data map[string]json.RawMessage) (string, error) {
	sessionID, ok := requiredString(data, "sessionID")
	if !ok || !isID(sessionID, "ses_") {
		return "", fmt.Errorf("%w: event sessionID", ErrMalformedEvent)
	}
	if event.Durable.AggregateID != sessionID {
		return "", fmt.Errorf("%w: durable aggregate %q, data session %q", ErrIdentityMismatch, event.Durable.AggregateID, sessionID)
	}
	return sessionID, nil
}

// GlobalFrameSessionID reports the durable session identity a global /api/event frame carries;
// non-session frames report ok=false so a watcher on the shared stream can skip them.
func GlobalFrameSessionID(frame Frame) (string, bool, error) {
	event, object, err := decodeEvent(frame)
	if err != nil {
		return "", false, err
	}
	if event.Durable == nil || !strings.HasPrefix(event.Type, "session.") {
		return "", false, nil
	}
	data, err := strictEventObject(object["data"])
	if err != nil {
		return "", false, err
	}
	sessionID, err := durableSessionIdentity(event, data)
	if err != nil {
		return "", false, err
	}
	return sessionID, true, nil
}

func decodeEvent(frame Frame) (Event, map[string]json.RawMessage, error) {
	object, err := strictObject(frame.Data)
	if err != nil {
		return Event{}, nil, fmt.Errorf("%w: %v", ErrMalformedEvent, err)
	}
	if err := rejectUnknownFields(object, "id", "type", "created", "data", "durable", "location", "metadata"); err != nil {
		return Event{}, nil, err
	}
	event := Event{}
	var ok bool
	if event.ID, ok = requiredString(object, "id"); !ok || !isID(event.ID, "evt_") {
		return Event{}, nil, ErrMalformedEvent
	}
	if event.Type, ok = requiredString(object, "type"); !ok {
		return Event{}, nil, ErrMalformedEvent
	}
	if raw, exists := object["data"]; !exists || !isJSONObject(raw) {
		return Event{}, nil, ErrMalformedEvent
	}
	if raw, exists := object["metadata"]; exists {
		metadata, err := strictEventObject(raw)
		if err != nil {
			return Event{}, nil, fmt.Errorf("%w: metadata must be an object", ErrMalformedEvent)
		}
		for _, value := range metadata {
			if err := validateJSONValue(value); err != nil {
				return Event{}, nil, fmt.Errorf("%w: metadata", ErrMalformedEvent)
			}
		}
	}
	if raw, exists := object["location"]; exists {
		location, err := strictEventObject(raw)
		if err != nil {
			return Event{}, nil, err
		}
		if err := rejectUnknownFields(location, "directory", "workspaceID"); err != nil {
			return Event{}, nil, err
		}
		if directory, ok := requiredString(location, "directory"); !ok || strings.TrimSpace(directory) == "" {
			return Event{}, nil, fmt.Errorf("%w: location directory", ErrMalformedEvent)
		}
		if _, err := optionalString(location, "workspaceID"); err != nil {
			return Event{}, nil, err
		}
	}
	if raw, exists := object["durable"]; exists {
		durable, err := decodeDurableCursor(raw)
		if err != nil {
			return Event{}, nil, err
		}
		event.Durable = &durable
	}
	if raw, exists := object["created"]; exists {
		var created int64
		if json.Unmarshal(raw, &created) != nil || created <= 0 {
			return Event{}, nil, fmt.Errorf("%w: created timestamp", ErrMalformedEvent)
		}
	}
	event.Data = append(json.RawMessage(nil), object["data"]...)
	return event, object, nil
}

func decodeDurableCursor(raw json.RawMessage) (DurableCursor, error) {
	object, err := strictObject(raw)
	if err != nil {
		return DurableCursor{}, ErrInvalidDurableCursor
	}
	if err := rejectUnknownFields(object, "aggregateID", "seq", "version"); err != nil {
		return DurableCursor{}, fmt.Errorf("%w: %v", ErrInvalidDurableCursor, err)
	}
	cursor := DurableCursor{}
	var ok bool
	if cursor.AggregateID, ok = requiredString(object, "aggregateID"); !ok || !isID(cursor.AggregateID, "ses_") {
		return DurableCursor{}, ErrInvalidDurableCursor
	}
	// The recorded vocabulary opens a session's sequence at 0 (session.created), so the
	// cursor is non-negative; the validator's boundary stays exclusive.
	if cursor.Seq, ok = requiredNonNegativeInt(object, "seq"); !ok {
		return DurableCursor{}, ErrInvalidDurableCursor
	}
	if cursor.Version, ok = requiredPositiveInt(object, "version"); !ok {
		return DurableCursor{}, ErrInvalidDurableCursor
	}
	return cursor, nil
}

func knownDurableEventVersion(eventType string) (uint64, bool) {
	switch eventType {
	case promptAdmittedEventType, stepStartedEventType, textEndedEventType, toolCalledEventType, toolSuccessEventType, toolFailedEventType, retriedEventType:
		return 1, true
	case stepEndedEventType, stepFailedEventType:
		return 2, true
	case executionStartedEventType, executionSucceededEventType, executionFailedEventType, executionInterruptedEventType,
		inboxEnqueuedEventType, recordedStepStartedEventType, recordedStepEndedEventType, recordedStepFailedEventType, recordedToolCalledEventType:
		return 1, true
	case recordedToolSuccessEventType:
		return 2, true
	default:
		return 0, false
	}
}

// recordedUninterpretedEventTypes are the durable 2.4.1 types this build knows the pinned
// bytes emit but deliberately does not interpret; they stay known, never an unknown diagnostic.
var recordedUninterpretedEventTypes = map[string]struct{}{
	"session.created":              {},
	"session.deleted":              {},
	"session.inbox.delivered":      {},
	"session.instructions.updated": {},
	"session.reasoning.ended":      {},
	"session.reasoning.started":    {},
	"session.renamed":              {},
	"session.step.first-token":     {},
	"session.step.streamed":        {},
	"session.text.ended":           {},
	"session.text.started":         {},
	"session.tool.input.ended":     {},
	"session.tool.input.started":   {},
}

// SessionEventValidator binds durable session events to one retained OpenCode session;
// duplicate, stale or cross-session events are terminal transport failures.
type SessionEventValidator struct {
	sessionID string
	after     uint64
	last      uint64
	failed    error
}

// NewSessionEventValidator requires the native session identity and the exact
// exclusive cursor passed in ?after=N.
func NewSessionEventValidator(sessionID string, after uint64) (*SessionEventValidator, error) {
	if !isID(sessionID, "ses_") {
		return nil, fmt.Errorf("%w: expected session id", ErrInvalidDurableCursor)
	}
	return &SessionEventValidator{sessionID: sessionID, after: after, last: after}, nil
}

// Observe preserves the original admission-only API. Call ObserveEvent when a
// watcher must retain unknown and newly-supported durable event types.
func (validator *SessionEventValidator) Observe(frame Frame) (PromptAdmittedEvent, error) {
	event, err := validator.ObserveEvent(frame)
	if err != nil {
		return PromptAdmittedEvent{}, err
	}
	if event.Kind != SessionEventPromptAdmitted || event.PromptAdmitted == nil {
		return PromptAdmittedEvent{}, validator.fail(fmt.Errorf("%w: session type %q", ErrUnsupportedEvent, event.Type))
	}
	return *event.PromptAdmitted, nil
}

// ObserveEvent validates one durable session event and returns it only after
// its identity and monotonic cursor have been proven. Unknown event types are
// valid observations when their envelope and session identity are valid.
func (validator *SessionEventValidator) ObserveEvent(frame Frame) (DecodedSessionEvent, error) {
	if validator == nil {
		return DecodedSessionEvent{}, fmt.Errorf("opencode session event validator is nil")
	}
	if validator.failed != nil {
		return DecodedSessionEvent{}, validator.failed
	}
	event, err := DecodeSessionEvent(frame)
	if err != nil {
		return DecodedSessionEvent{}, validator.fail(err)
	}
	if event.Durable.AggregateID != validator.sessionID || event.SessionID != validator.sessionID {
		return DecodedSessionEvent{}, validator.fail(fmt.Errorf("%w: expected session %q", ErrIdentityMismatch, validator.sessionID))
	}
	if event.Durable.Seq <= validator.after || event.Durable.Seq <= validator.last {
		return DecodedSessionEvent{}, validator.fail(fmt.Errorf("%w: last %d, got %d", ErrCursorRegression, validator.last, event.Durable.Seq))
	}
	validator.last = event.Durable.Seq
	return event, nil
}

func (validator *SessionEventValidator) fail(err error) error {
	validator.failed = err
	return err
}

// LastCursor returns the last accepted exclusive sequence.
func (validator *SessionEventValidator) LastCursor() uint64 {
	if validator == nil {
		return 0
	}
	return validator.last
}
