package collector

import "encoding/json"

// Scrubber runs before any turn is capped, encoded, or batched. There is no
// pass-through default: tests construct ScrubberFunc{} explicitly.
type Scrubber interface {
	ScrubText(text string) string
	ScrubPayload(payload json.RawMessage) json.RawMessage
}

// ScrubberFunc adapts function hooks, primarily for tests.
type ScrubberFunc struct {
	Text    func(string) string
	Payload func(json.RawMessage) json.RawMessage
}

func (f ScrubberFunc) ScrubText(text string) string {
	if f.Text == nil {
		return text
	}
	return f.Text(text)
}

func (f ScrubberFunc) ScrubPayload(payload json.RawMessage) json.RawMessage {
	if f.Payload == nil || len(payload) == 0 {
		return payload
	}
	return f.Payload(payload)
}
