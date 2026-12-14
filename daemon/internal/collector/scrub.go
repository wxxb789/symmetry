package collector

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrScrubTransient marks a scrub-engine failure that is not attributable to
// one record (for example an unavailable credential registry). The collector
// halts and retries without advancing any watermark.
var ErrScrubTransient = errors.New("collector: transient scrub engine failure")

// OmittedScrubField replaces a source-level metadata field whose scrubber
// returned a deterministic failure. Record content and payloads are never
// replaced by a marker; they are quarantined as whole drafts instead.
const OmittedScrubField = "[OMITTED:SCRUB_FAILED]"

// Scrubber runs before any turn is capped, encoded, or batched. There is no
// pass-through default: tests construct ScrubberFunc{} explicitly. A returned
// error never becomes empty text: transient failures halt the pass, while
// deterministic failures quarantine one draft and advance the watermark.
type Scrubber interface {
	ScrubText(text string) (string, error)
	ScrubPayload(payload json.RawMessage) (json.RawMessage, error)
}

// ScrubberFunc adapts function hooks, primarily for tests. Text and Payload are
// the infallible legacy hooks; TextE and PayloadE take precedence when set.
type ScrubberFunc struct {
	Text     func(string) string
	Payload  func(json.RawMessage) json.RawMessage
	TextE    func(string) (string, error)
	PayloadE func(json.RawMessage) (json.RawMessage, error)
}

func (f ScrubberFunc) ScrubText(text string) (string, error) {
	switch {
	case f.TextE != nil:
		return f.TextE(text)
	case f.Text != nil:
		return f.Text(text), nil
	default:
		return text, nil
	}
}

func (f ScrubberFunc) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	switch {
	case f.PayloadE != nil:
		return f.PayloadE(payload)
	case f.Payload != nil:
		return f.Payload(payload), nil
	default:
		return payload, nil
	}
}

// scrubFailure annotates the failing operation for diagnostics without ever
// including the plaintext value.
func scrubFailure(op string, err error) error {
	return fmt.Errorf("scrub %s: %w", op, err)
}

// scrubSessionField scrubs source-level metadata. Transient errors propagate so
// the engine halts; deterministic failures use the explicit omission marker so
// arbitrary log text never enters a wire envelope and no single header can
// deadlock a whole source.
func scrubSessionField(scrubber Scrubber, value string, max int) (string, error) {
	if value == "" {
		return "", nil
	}
	scrubbed, err := scrubber.ScrubText(value)
	if err != nil {
		if errors.Is(err, ErrScrubTransient) {
			return "", err
		}
		return OmittedScrubField, nil
	}
	return truncateUTF8(scrubbed, max), nil
}
