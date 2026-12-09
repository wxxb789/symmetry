package collector

import "encoding/json"

// Scrubber runs before any turn is capped or batched. Goal 0012's scrubber
// implements this interface directly.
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

type passThroughScrubber struct{}

func (passThroughScrubber) ScrubText(text string) string { return text }

func (passThroughScrubber) ScrubPayload(payload json.RawMessage) json.RawMessage {
	return payload
}

// PassThroughScrubber is the no-op default; production wiring injects the
// real pre-emission scrubber.
func PassThroughScrubber() Scrubber { return passThroughScrubber{} }
