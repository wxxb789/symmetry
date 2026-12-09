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
	kind       string
	values     [][]byte
	offset     int
	pemEnd     []byte
	pemPending bool
}

// NewStreamScrubber returns a streaming prose scrubber and pins the registry's
// active credential snapshot at creation so a rotation before the first Feed
// cannot retire an in-flight producer's secret. registry may be nil.
func NewStreamScrubber(registry *Registry) *StreamScrubber {
	initial := registry.snapshot()
	return &StreamScrubber{
		registry: registry,
		retained: initial,
		source:   initial,
	}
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
		if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start ||
			(foundCandidate.start == foundMatch.start && (foundCandidate.open || foundCandidate.end >= foundMatch.end))) {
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
					s.enterWithheld(foundCandidate, rest)
					if s.withheld == nil {
						continue
					}
				} else {
					s.pending = s.pending[:0]
				}
				break
			}
			if span > MaxStreamCandidateBytes {
				out = append(out, WithheldSpanPlaceholder...)
				stats.WithheldSpans++
				s.pending = s.pending[:copy(s.pending, rest[span:])]
				continue
			}
			out = append(out, redactionPlaceholder(foundCandidate.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, rest[span:])]
			continue
		}
		if hasMatch {
			out = append(out, s.pending[:foundMatch.start]...)
			if foundMatch.end-foundMatch.start > MaxStreamCandidateBytes {
				out = append(out, WithheldSpanPlaceholder...)
				stats.WithheldSpans++
			} else {
				out = append(out, redactionPlaceholder(foundMatch.kind)...)
				stats.RedactedCount++
			}
			s.pending = s.pending[:copy(s.pending, s.pending[foundMatch.end:])]
			continue
		}
		hold := suffixHold(s.pending)
		if final {
			hold = 0
		}
		if emit := len(s.pending) - hold; emit > 0 {
			out = append(out, s.pending[:emit]...)
			s.pending = s.pending[:copy(s.pending, s.pending[emit:])]
		}
		break
	}
	return out
}

func (s *StreamScrubber) enterWithheld(found candidate, rest []byte) {
	span := &withheldSpan{kind: found.kind}
	switch found.kind {
	case kindPEM:
		if found.headerDone {
			span.pemEnd = buildPEMEndMarker(found.label)
			s.withheld = span
			keep := len(span.pemEnd) - 1
			if keep > len(rest) {
				keep = len(rest)
			}
			s.pending = s.pending[:copy(s.pending, rest[len(rest)-keep:])]
			return
		}
		span.pemPending = true
		s.withheld = span
		s.pending = s.pending[:0]
		return
	case kindTeamCred:
		span.values = append([][]byte(nil), found.values...)
		span.offset = found.progress
		s.withheld = span
		s.pending = s.pending[:0]
		return
	default:
		s.withheld = span
		s.pending = s.pending[:0]
	}
}

// advanceWithheld consumes bytes that belong to an already-withheld span and
// reports whether normal scanning may resume. Each kind resumes only at a
// proven boundary, never at arbitrary whitespace inside the secret.
func (s *StreamScrubber) advanceWithheld() ([]byte, bool) {
	switch s.withheld.kind {
	case kindPEM:
		if s.withheld.pemPending {
			return s.consumeUntil(func(value byte) bool { return value == '\n' })
		}
		if index := bytes.Index(s.pending, s.withheld.pemEnd); index >= 0 {
			s.pending = s.pending[:copy(s.pending, s.pending[index+len(s.withheld.pemEnd):])]
			s.withheld = nil
			return nil, true
		}
		s.retainSuffix(len(s.withheld.pemEnd) - 1)
		return nil, false
	case kindTeamCred:
		active := s.withheld.values
		offset := s.withheld.offset
		for len(s.pending) > 0 && len(active) > 0 {
			nextByte := s.pending[0]
			var matching [][]byte
			completed := false
			for _, value := range active {
				if offset < len(value) && value[offset] == nextByte {
					if offset+1 == len(value) {
						completed = true
					} else {
						matching = append(matching, value)
					}
				}
			}
			if len(matching) == 0 && !completed {
				s.withheld = nil
				return nil, true
			}
			offset++
			s.pending = s.pending[:copy(s.pending, s.pending[1:])]
			active = matching
			if len(active) == 0 {
				s.withheld = nil
				return nil, true
			}
		}
		s.withheld.values = active
		s.withheld.offset = offset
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
	initial := s.registry.snapshot()
	s.pending = s.pending[:0]
	s.withheld = nil
	s.retained = initial
	s.source = initial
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
