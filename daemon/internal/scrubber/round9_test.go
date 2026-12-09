package scrubber

import (
	"strings"
	"testing"
)

// TestStreamScrubberRound9NormalLongURISchemeAndProbeRetention covers R9:
//  1. P1-1: normal streaming chunk ending in a valid letter-led URI scheme
//     with a >32-byte digit run (both within MaxStreamCandidateBytes and
//     overflowing MaxStreamCandidateBytes) followed by "://user:pass@host/path"
//     in the next chunk must redact/withhold the userinfo.
//  2. P2-1: provisional URI probe bytes within MaxStreamCandidateBytes (e.g.
//     100-byte digit run after an oversized credential ending in a short scheme)
//     must ALL be preserved and emitted intact when a later delimiter disproves
//     the URI opener; withholding commits only when the probe actually exceeds
//     MaxStreamCandidateBytes.
func TestStreamScrubberRound9NormalLongURISchemeAndProbeRetention(t *testing.T) {
	t.Run("normal_stream_long_uri_scheme_within_bound_redacts_userinfo", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		scheme := "a" + strings.Repeat("9", 64)
		canary := "CANARY_NORMAL_STREAM_LONG_SCHEME"
		out1, _ := s.Feed([]byte("prefix " + scheme))
		if string(out1) != "prefix " {
			t.Fatalf("Feed(chunk1) emitted %q, want %q", string(out1), "prefix ")
		}
		out2, _ := s.Feed([]byte("://user:" + canary + "@host.example/path SAFE_AFTER_NORMAL_LONG_URI"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("normal stream long URI scheme leaked userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, redactionPlaceholder(kindURI)) {
			t.Fatalf("normal stream long URI scheme was not redacted with URI placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER_NORMAL_LONG_URI") {
			t.Fatalf("safe text after normal stream long URI was not emitted: %q", full)
		}
	})

	t.Run("normal_stream_long_uri_scheme_overflow_carries_opener_to_withheld", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		scheme := "a" + strings.Repeat("8", MaxStreamCandidateBytes+64)
		canary := "CANARY_NORMAL_STREAM_OVERFLOW_SCHEME"
		out1, _ := s.Feed([]byte("prefix " + scheme))
		if !strings.HasPrefix(string(out1), "prefix ") {
			t.Fatalf("Feed(chunk1) missing prefix: %q", string(out1))
		}
		if !strings.Contains(string(out1), WithheldSpanPlaceholder) {
			t.Fatalf("Feed(chunk1) overflowing scheme did not emit withheld placeholder: %q", string(out1))
		}
		out2, _ := s.Feed([]byte("://user:" + canary + "@host.example/path SAFE_AFTER_OVERFLOW_LONG_URI"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("normal stream overflowing URI scheme leaked userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_OVERFLOW_LONG_URI") {
			t.Fatalf("safe text after overflowing URI scheme was not emitted: %q", full)
		}
	})

	t.Run("normal_stream_long_uri_scheme_disproven_emits_full_scheme", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		scheme := "a" + strings.Repeat("5", 100)
		out1, _ := s.Feed([]byte("prefix " + scheme))
		out2, _ := s.Feed([]byte(" SAFE_BENIGN_TEXT"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		want := "prefix " + scheme + " SAFE_BENIGN_TEXT"
		if full != want {
			t.Fatalf("disproven normal long scheme emitted %q, want %q", full, want)
		}
	})

	t.Run("provisional_uri_probe_within_bound_preserves_all_benign_bytes_on_disproof", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("q", MaxStreamCandidateBytes+32) + " a"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		out1, _ := s.Feed([]byte(oversizedCred))
		benignRun := strings.Repeat("4", 100)
		out2, _ := s.Feed([]byte(benignRun + " SAFE_AFTER_BENIGN_PROBE"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		wantTail := benignRun + " SAFE_AFTER_BENIGN_PROBE"
		if !strings.HasSuffix(full, wantTail) {
			t.Fatalf("disproven URI probe dropped benign continuation bytes: got %q, want suffix %q", full, wantTail)
		}
	})

	t.Run("punctuation_prefixed_uri_scheme_agrees_across_one_chunk_and_splits", func(t *testing.T) {
		for _, prefix := range []string{"+", "-", ".", "++", "--", "..", "9"} {
			t.Run("prefix_"+prefix, func(t *testing.T) {
				canary := "CANARY_PUNCT_URI_SECRET_" + prefix
				fullInput := prefix + "https://user:" + canary + "@host.example/path SAFE_AFTER_PUNCT_URI"

				wantOneChunk := prefix + redactionPlaceholder(kindURI) + " SAFE_AFTER_PUNCT_URI"

				// 1. Complete recognition via firstMatch and single-chunk streaming.
				m, ok := firstMatch([]byte(fullInput), nil)
				if !ok || m.kind != kindURI || m.start != len(prefix) {
					t.Fatalf("firstMatch(%q) = (%+v, %v), want kind=%s start=%d", prefix, m, ok, kindURI, len(prefix))
				}
				sOne := NewStreamScrubber(nil)
				oneOut1, oneStats1 := sOne.Feed([]byte(fullInput))
				oneOut2, oneStats2 := sOne.FlushIncomplete()
				oneStats1.Add(oneStats2)
				oneChunk := string(oneOut1) + string(oneOut2)
				if strings.Contains(oneChunk, canary) {
					t.Fatalf("one-chunk Feed(%q) leaked canary: %q", prefix, oneChunk)
				}
				if oneChunk != wantOneChunk || oneStats1.RedactedCount != 1 {
					t.Fatalf("one-chunk Feed(%q) = (%q, redacted=%d), want (%q, redacted=1)", prefix, oneChunk, oneStats1.RedactedCount, wantOneChunk)
				}

				// 2. Streaming split right before "://" (and across ":" and ":/").
				for _, splitAt := range []int{len(prefix) + len("https"), len(prefix) + len("https:"), len(prefix) + len("https:/")} {
					s := NewStreamScrubber(nil)
					out1, _ := s.Feed([]byte(fullInput[:splitAt]))
					out2, _ := s.Feed([]byte(fullInput[splitAt:]))
					out3, _ := s.FlushIncomplete()
					streamed := string(out1) + string(out2) + string(out3)
					if strings.Contains(streamed, canary) {
						t.Fatalf("StreamScrubber(%q, split=%d) leaked canary: %q", prefix, splitAt, streamed)
					}
					if streamed != wantOneChunk {
						t.Fatalf("StreamScrubber(%q, split=%d) = %q, want %q", prefix, splitAt, streamed, wantOneChunk)
					}
				}

				// 3. Withheld tracker seeding across overflow with punctuation-prefixed scheme.
				reg := NewRegistry()
				oversizedCred := "cred-" + strings.Repeat("k", MaxStreamCandidateBytes+32) + " " + prefix + "https"
				if err := reg.Replace([]string{oversizedCred}); err != nil {
					t.Fatalf("Replace() error = %v", err)
				}
				s := NewStreamScrubber(reg)
				out1, _ := s.Feed([]byte(oversizedCred))
				out2, _ := s.Feed([]byte("://user:" + canary + "@host.example/path SAFE_AFTER_OVERFLOW_PUNCT_URI"))
				out3, _ := s.FlushIncomplete()
				overflowed := string(out1) + string(out2) + string(out3)
				if strings.Contains(overflowed, canary) {
					t.Fatalf("overflowed StreamScrubber(%q) leaked canary: %q", prefix, overflowed)
				}
				if !strings.Contains(overflowed, "SAFE_AFTER_OVERFLOW_PUNCT_URI") {
					t.Fatalf("overflowed StreamScrubber(%q) dropped safe tail: %q", prefix, overflowed)
				}
			})
		}
	})
}
