package scrubber

import "bytes"

// StreamScrubber redacts prose deltas while holding uncommitted candidate
// spans across arbitrary chunk boundaries. A candidate that exceeds
// MaxStreamCandidateBytes or is unresolved when the stream ends is withheld,
// never emitted raw.
type StreamScrubber struct {
	registry *Registry
	pending  []byte
	withheld *withheldSpan
	retained *credentialSet
	source   *credentialSet
	total    ScrubStats
}

// withheldSpan is the bounded continuation state of a withheld candidate.
// Keeping the exact type-specific continuation avoids resuming on bytes that
// are still part of the secret.
type withheldSpan struct {
	kind   string
	value  []byte
	offset int
	pemEnd []byte
}

// NewStreamScrubber returns a streaming prose scrubber. registry may be nil.
func NewStreamScrubber(registry *Registry) *StreamScrubber {
	return &StreamScrubber{registry: registry}
}

// Feed consumes one arbitrary chunk and returns only bytes that are safe to
// emit now. Candidate tails stay buffered until resolved or withheld.
func (s *StreamScrubber) Feed(chunk []byte) ([]byte, ScrubStats) {
	var stats ScrubStats
	if len(chunk) > 0 {
		s.pending = append(s.pending, chunk...)
	}
	credentials := s.credentials()
	var out []byte
	if s.withheld != nil {
		emitted, done := s.advanceWithheld()
		out = append(out, emitted...)
		if !done {
			s.total.Add(stats)
			return out, stats
		}
	}
	out = append(out, s.drain(credentials, false, &stats)...)
	s.total.Add(stats)
	return out, stats
}

// FlushIncomplete withholds any unresolved trailing span. Use it when a
// producer intentionally ends a stream mid-span.
func (s *StreamScrubber) FlushIncomplete() ([]byte, ScrubStats) {
	return s.flush()
}

// FlushOnShutdown withholds any unresolved trailing span so a daemon restart
// cannot emit a partially resolved credential.
func (s *StreamScrubber) FlushOnShutdown() ([]byte, ScrubStats) {
	return s.flush()
}

func (s *StreamScrubber) flush() ([]byte, ScrubStats) {
	var stats ScrubStats
	s.withheld = nil
	out := s.drain(s.credentials(), true, &stats)
	if len(s.pending) > 0 {
		out = append(out, WithheldSpanPlaceholder...)
		stats.WithheldSpans++
		s.pending = s.pending[:0]
	}
	s.total.Add(stats)
	return out, stats
}

// drain commits every resolved span. Unresolved bytes stay in pending.
func (s *StreamScrubber) drain(credentials *credentialSet, final bool, stats *ScrubStats) []byte {
	var out []byte
	for len(s.pending) > 0 {
		foundMatch, hasMatch := firstMatch(s.pending, credentials)
		foundCandidate, hasCandidate := firstCandidate(s.pending, final, credentials)
		if hasCandidate && (!hasMatch || foundCandidate.start <= foundMatch.start) {
			out = append(out, s.pending[:foundCandidate.start]...)
			rest := s.pending[foundCandidate.start:]
			span := foundCandidate.end - foundCandidate.start
			if span <= 0 || span > len(rest) {
				span = len(rest)
			}
			if foundCandidate.open {
				if !final && len(rest) <= MaxStreamCandidateBytes {
					s.pending = s.pending[:copy(s.pending, rest)]
					break
				}
				out = append(out, WithheldSpanPlaceholder...)
				stats.WithheldSpans++
				if !final {
					s.withheld = newWithheldSpan(foundCandidate)
				}
				s.pending = s.pending[:0]
				break
			}
			out = append(out, redactionPlaceholder(foundCandidate.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, rest[span:])]
			continue
		}
		if hasMatch {
			out = append(out, s.pending[:foundMatch.start]...)
			out = append(out, redactionPlaceholder(foundMatch.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, s.pending[foundMatch.end:])]
			continue
		}
		hold := suffixHold(s.pending)
		if emit := len(s.pending) - hold; emit > 0 {
			out = append(out, s.pending[:emit]...)
			s.pending = s.pending[:copy(s.pending, s.pending[emit:])]
		}
		break
	}
	return out
}

func newWithheldSpan(found candidate) *withheldSpan {
	span := &withheldSpan{kind: found.kind}
	switch found.kind {
	case kindPEM:
		span.pemEnd = append(append(append([]byte(nil), pemEndPrefix...), found.label...), pemDashBytes...)
	case kindTeamCred:
		span.value = found.value
		span.offset = found.progress
	}
	return span
}

// advanceWithheld consumes bytes that belong to an already-withheld span and
// reports whether normal scanning may resume. Each kind resumes only at a
// proven boundary, never at arbitrary whitespace inside the secret.
func (s *StreamScrubber) advanceWithheld() ([]byte, bool) {
	switch s.withheld.kind {
	case kindPEM:
		if index := bytes.Index(s.pending, s.withheld.pemEnd); index >= 0 {
			s.pending = s.pending[:copy(s.pending, s.pending[index+len(s.withheld.pemEnd):])]
			s.withheld = nil
			return nil, true
		}
		s.retainSuffix(len(s.withheld.pemEnd) - 1)
		return nil, false
	case kindTeamCred:
		value := s.withheld.value
		offset := s.withheld.offset
		for offset < len(value) && len(s.pending) > 0 && s.pending[0] == value[offset] {
			offset++
			s.pending = s.pending[:copy(s.pending, s.pending[1:])]
		}
		s.withheld.offset = offset
		if offset == len(value) || len(s.pending) > 0 {
			s.withheld = nil
			return nil, true
		}
		return nil, false
	case kindURI:
		return s.consumeUntil(isURITerminator)
	default:
		return s.consumeUntil(func(value byte) bool { return !isSpanByte(value) })
	}
}

func (s *StreamScrubber) consumeUntil(isDelimiter func(byte) bool) ([]byte, bool) {
	for index, value := range s.pending {
		if isDelimiter(value) {
			delimiter := s.pending[index]
			s.pending = s.pending[:copy(s.pending, s.pending[index+1:])]
			s.withheld = nil
			return []byte{delimiter}, true
		}
	}
	s.pending = s.pending[:0]
	return nil, false
}

func (s *StreamScrubber) retainSuffix(count int) {
	if len(s.pending) > count {
		s.pending = s.pending[:copy(s.pending, s.pending[len(s.pending)-count:])]
	}
}

// credentials returns the snapshot this stream may match: the active registry
// values plus every value it has already observed, so an atomic registry
// replacement cannot drop an in-flight credential.
func (s *StreamScrubber) credentials() *credentialSet {
	current := s.registry.snapshot()
	if s.retained != nil && s.source == current {
		return s.retained
	}
	s.retained = mergeCredentialSets(s.retained, current)
	s.source = current
	return s.retained
}

// Reset discards buffered bytes and cumulative counters.
func (s *StreamScrubber) Reset() {
	s.pending = s.pending[:0]
	s.withheld = nil
	s.retained = nil
	s.source = nil
	s.total = ScrubStats{}
}

// PendingBytes reports the currently held, uncommitted byte count.
func (s *StreamScrubber) PendingBytes() int {
	return len(s.pending)
}

// Total reports cumulative actions across feeds and flushes.
func (s *StreamScrubber) Total() ScrubStats {
	return s.total
}
