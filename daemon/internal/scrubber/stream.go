package scrubber

import "bytes"

// StreamScrubber redacts prose deltas while holding uncommitted candidate
// spans across arbitrary chunk boundaries. A candidate that exceeds
// MaxStreamCandidateBytes or is flushed mid-span is withheld, never emitted
// raw.
type StreamScrubber struct {
	registry    *Registry
	pending     []byte
	withholding string
	total       ScrubStats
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
	credentials := s.registry.snapshot()
	var out []byte
	if s.withholding != "" {
		out = append(out, s.consumeWithheld()...)
		if s.withholding != "" {
			s.total.Add(stats)
			return out, stats
		}
	}
	for {
		foundMatch, hasMatch := firstMatch(s.pending, credentials)
		foundCandidate, hasCandidate := firstCandidate(s.pending, false)
		if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start ||
			(foundCandidate.start == foundMatch.start && foundCandidate.open)) {
			prefix := s.pending[:foundCandidate.start]
			rest := s.pending[foundCandidate.start:]
			end := foundCandidate.end - foundCandidate.start
			if end <= 0 || end > len(rest) {
				end = len(rest)
			}
			if foundCandidate.open {
				if len(rest) > MaxStreamCandidateBytes {
					out = append(out, prefix...)
					out = append(out, WithheldSpanPlaceholder...)
					stats.WithheldSpans++
					s.withholding = foundCandidate.kind
					s.pending = s.pending[:0]
					break
				}
				out = append(out, prefix...)
				s.pending = s.pending[:copy(s.pending, rest)]
				break
			}
			out = append(out, prefix...)
			out = append(out, redactionPlaceholder(foundCandidate.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, rest[end:])]
			continue
		}
		if hasMatch {
			out = append(out, s.pending[:foundMatch.start]...)
			out = append(out, redactionPlaceholder(foundMatch.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, s.pending[foundMatch.end:])]
			continue
		}
		hold := suffixHold(s.pending, credentials)
		if hold > MaxStreamCandidateBytes {
			out = append(out, WithheldSpanPlaceholder...)
			stats.WithheldSpans++
			s.withholding = kindTeamCred
			s.pending = s.pending[:0]
			break
		}
		emit := len(s.pending) - hold
		if emit > 0 {
			out = append(out, s.pending[:emit]...)
			s.pending = s.pending[:copy(s.pending, s.pending[emit:])]
		}
		break
	}
	s.total.Add(stats)
	return out, stats
}

func (s *StreamScrubber) consumeWithheld() []byte {
	switch s.withholding {
	case kindPEM:
		index := bytes.Index(s.pending, pemEndShortBytes)
		if index < 0 {
			s.retainWithheldCarry()
			return nil
		}
		rest := s.pending[index+len(pemEndShortBytes):]
		closeOffset := bytes.Index(rest, pemDashBytes)
		if closeOffset < 0 || bytes.IndexAny(rest[:closeOffset], "\r\n") >= 0 {
			s.retainWithheldCarry()
			return nil
		}
		end := index + len(pemEndShortBytes) + closeOffset + len(pemDashBytes)
		s.pending = s.pending[:copy(s.pending, s.pending[end:])]
		s.withholding = ""
		return nil
	case kindURI:
		return s.consumeUntil(isURITerminator)
	case kindTeamCred:
		return s.consumeUntil(isWithheldDelimiter)
	default:
		return s.consumeUntil(func(value byte) bool { return !isSpanByte(value) })
	}
}

func (s *StreamScrubber) consumeUntil(isDelimiter func(byte) bool) []byte {
	for index, value := range s.pending {
		if isDelimiter(value) {
			delimiter := s.pending[index]
			s.pending = s.pending[:copy(s.pending, s.pending[index+1:])]
			s.withholding = ""
			return []byte{delimiter}
		}
	}
	s.pending = s.pending[:0]
	return nil
}

func isWithheldDelimiter(value byte) bool {
	switch value {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>', '(', ')', '[', ']', '{', '}', ',', ';':
		return true
	}
	return false
}

func (s *StreamScrubber) retainWithheldCarry() {
	const carry = 16
	if len(s.pending) > carry {
		s.pending = s.pending[:copy(s.pending, s.pending[len(s.pending)-carry:])]
	}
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
	if s.withholding != "" {
		s.pending = s.pending[:0]
		s.withholding = ""
	}
	credentials := s.registry.snapshot()
	var out []byte
	for len(s.pending) > 0 {
		foundMatch, hasMatch := firstMatch(s.pending, credentials)
		foundCandidate, hasCandidate := firstCandidate(s.pending, true)
		if hasCandidate && (!hasMatch || foundCandidate.start < foundMatch.start) {
			out = append(out, s.pending[:foundCandidate.start]...)
			out = append(out, WithheldSpanPlaceholder...)
			stats.WithheldSpans++
			s.pending = s.pending[:0]
			break
		}
		if hasMatch {
			out = append(out, s.pending[:foundMatch.start]...)
			out = append(out, redactionPlaceholder(foundMatch.kind)...)
			stats.RedactedCount++
			s.pending = s.pending[:copy(s.pending, s.pending[foundMatch.end:])]
			continue
		}
		break
	}
	if len(s.pending) > 0 {
		hold := suffixHold(s.pending, credentials)
		safe := len(s.pending) - hold
		if safe > 0 {
			out = append(out, s.pending[:safe]...)
		}
		if hold > 0 {
			out = append(out, WithheldSpanPlaceholder...)
			stats.WithheldSpans++
		}
		s.pending = s.pending[:0]
	}
	s.total.Add(stats)
	return out, stats
}

// Reset discards buffered bytes and cumulative counters.
func (s *StreamScrubber) Reset() {
	s.pending = s.pending[:0]
	s.withholding = ""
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
