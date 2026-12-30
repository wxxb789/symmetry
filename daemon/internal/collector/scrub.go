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
// pass-through default. A returned error never becomes empty text: transient failures halt the pass, while
// deterministic failures quarantine one draft and advance the watermark.
type Scrubber interface {
	ScrubText(text string) (string, error)
	ScrubPayload(payload json.RawMessage) (json.RawMessage, error)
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
