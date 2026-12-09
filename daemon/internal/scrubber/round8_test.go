package scrubber

import (
	"strings"
	"testing"
)

// TestStreamScrubberRound8LongURISchemePEMCoalescingAndPendingBytes covers R8:
//  1. P1-1a: long letter-led URI scheme ending in >maxURISchemeHold digits
//     BEFORE the overflow boundary must retain uriSchemeOpen so "://user:pass@host"
//     in the next feed is withheld instead of leaking userinfo.
//  2. P1-1b: valid letter-led URI scheme crossing the overflow boundary into a
//     >maxURISchemeHold+len(pemBeginBytes) digit run (hitting the probe cap)
//     must stay fail-closed and still withhold "://user:pass@host" afterward.
//  3. P1-3: coalescing a newly resolved same-label PEM header in withheld mode
//     (and during pre-overflow candidate overlap) must keep the newest
//     post-header boundary (shortest eligible tail) so closing dashes of the
//     second BEGIN header can never satisfy END prematurely.
//  4. P3-1: PendingBytes() must include provisionally buffered probeBuf bytes.
func TestStreamScrubberRound8LongURISchemePEMCoalescingAndPendingBytes(t *testing.T) {
	t.Run("long_uri_scheme_digits_before_overflow_boundary", func(t *testing.T) {
		reg := NewRegistry()
		// Oversized exact credential ends in a valid letter-led URI scheme
		// followed by >maxURISchemeHold (64) digits so the final 32 bytes have
		// no ASCII letter at all.
		oversizedCred := "cred-" + strings.Repeat("x", MaxStreamCandidateBytes+32) + " s" + strings.Repeat("9", maxURISchemeHold+32)
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_LONG_SCHEME_BEFORE_OVERFLOW"
		out1, _ := s.Feed([]byte(oversizedCred))
		out2, _ := s.Feed([]byte("://user:" + canary + "@host.example/path SAFE_AFTER_LONG_URI_1"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("long URI scheme before overflow leaked userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_LONG_URI_1") {
			t.Fatalf("safe text after long URI was not emitted: %q", full)
		}
	})

	t.Run("long_uri_scheme_digits_hitting_probe_cap_after_overflow", func(t *testing.T) {
		reg := NewRegistry()
		// Oversized exact credential ends right at the single leading scheme
		// letter 'a'; the next feed supplies >maxURISchemeHold+len(pemBeginBytes)
		// digits (exceeding the provisional probe cap) before "://user:pass@host".
		oversizedCred := "cred-" + strings.Repeat("y", MaxStreamCandidateBytes+32) + " a"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_LONG_SCHEME_AFTER_PROBE_CAP"
		out1, _ := s.Feed([]byte(oversizedCred))
		longDigits := strings.Repeat("7", maxURISchemeHold+len(pemBeginBytes)+24)
		out2, _ := s.Feed([]byte(longDigits + "://user:" + canary + "@host.example/path SAFE_AFTER_LONG_URI_2"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("long URI scheme hitting probe cap leaked userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_LONG_URI_2") {
			t.Fatalf("safe text after long URI was not emitted: %q", full)
		}
	})

	t.Run("long_uri_scheme_hitting_probe_cap_then_disproven_resumes_cleanly", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("z", MaxStreamCandidateBytes+32) + " a"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		out1, _ := s.Feed([]byte(oversizedCred))
		longDigits := strings.Repeat("4", maxURISchemeHold+len(pemBeginBytes)+24)
		out2, _ := s.Feed([]byte(longDigits + " SAFE_AFTER_NON_URI"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if !strings.Contains(full, "SAFE_AFTER_NON_URI") {
			t.Fatalf("safe text after disproven held URI scheme was not emitted: %q", full)
		}
	})

	t.Run("same_label_pem_coalescing_uses_newest_post_header_boundary", func(t *testing.T) {
		// Construct a stream where an older RSA PRIVATE KEY tracker is open in
		// withheld mode, then a second same-label BEGIN header arrives whose
		// closing dashes immediately follow "-----END RSA PRIVATE KEY" inside
		// a malformed/crafted overlap so the older tracker's tail ends in
		// "-----END RSA PRIVATE KEY" while the new BEGIN header resolves on the
		// exact same closing "-----" (wait: or a partial END prefix precedes
		// the closing dashes). Specifically:
		//   1) First block enters withheld mode: "-----BEGIN RSA PRIVATE KEY-----\n" + padding > MaxStreamCandidateBytes.
		//   2) Next feed has a second BEGIN header that embeds "-----END RSA PRIVATE KEY"
		//      immediately before its closing "-----" — or in general, where
		//      the older tracker's tail ends in a prefix of endMarker right as
		//      the second same-label BEGIN header finishes.
		// Even simpler: a label whose END marker is "-----END PRIVATE KEY-----".
		// The older tracker sees "-----BEGIN PRIVATE KEY-----" followed by
		// body, then "-----END PRIVATE KEY" (20 bytes, 1 byte short of "-----"
		// — wait, it needs "-----BEGIN PRIVATE KEY-----" to complete right at
		// the closing "-----"!). How can a second BEGIN header's closing "-----"
		// finish an older END?
		// Example: label = "A PRIVATE KEY" -> END is "-----END A PRIVATE KEY-----".
		// Wait: inside a second header "-----BEGIN A PRIVATE KEY-----", the
		// prefix is "-----BEGIN A PRIVATE KEY" (NOT "-----END ...").
		// What if the second header resolves when the older tracker's tail ends
		// in "-----END A PRIVATE KEY" + partial dashes? No, the bytes before
		// "-----" of the second header are "-----BEGIN A PRIVATE KEY", which
		// starts with "-----" — the FIRST 5 dashes of "-----BEGIN A PRIVATE KEY-----"!
		// YES! Look at what happens when the older tracker sees:
		//   "-----END A PRIVATE KEY" followed IMMEDIATELY by "-----BEGIN A PRIVATE KEY-----"!
		// At the 5th '-' of "-----BEGIN...", the OLDER tracker finishes its END
		// marker ("-----END A PRIVATE KEY-----"), while pemPrefixMask is at
		// "-----" and starts the pending PEM header for the second block!
		// Wait: what if the older tracker's tail ends in "-----" right after
		// the second BEGIN header closes?
		// At the 5th '-' of "-----BEGIN PRIVATE KEY-----" (the CLOSING dashes),
		// BOTH trackers are active:
		//   - Suppose first block has label "PRIVATE KEY", still open.
		//   - Inside body: second header "-----BEGIN PRIVATE KEY-----" completes!
		//   - Its closing dashes are "-----". The OLDER tracker's tail ends in
		//     "-----" (length 5, because maxKeep = len(endMarker)-1 = 24, so tail
		//     is 24 bytes ending in "-----"!).
		//   - The NEWER tracker's tail after its header is EMPTY (length 0)!
		//   - Before the fix, coalescing kept the OLDER tracker's 24-byte tail
		//     ending in "-----" instead of the newer tracker's empty tail!
		//   - Then if the body of the second block starts IMMEDIATELY with
		//     "END PRIVATE KEY-----" (no leading dashes!), the older tail's
		//     trailing "-----" + "END PRIVATE KEY-----" matched
		//     "-----END PRIVATE KEY-----" and closed the second block prematurely!
		s := NewStreamScrubber(nil)
		first := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", MaxStreamCandidateBytes+64) + "\n"
		out1, _ := s.Feed([]byte(first))

		// Second same-label BEGIN header immediately followed by
		// "END PRIVATE KEY-----" (missing leading dashes — NOT a valid END for
		// the second block!), then the real second block secret, then real END.
		canary := "CANARY_SECOND_PEM_BLOCK_SECRET_BODY"
		second := "-----BEGIN PRIVATE KEY-----END PRIVATE KEY-----\n" + canary + "\n-----END PRIVATE KEY----- SAFE_AFTER_SECOND_PEM"
		out2, _ := s.Feed([]byte(second))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("same-label PEM coalescing closed second block on closing dashes of BEGIN header and leaked %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_SECOND_PEM") {
			t.Fatalf("safe text after second PEM block was not emitted: %q", full)
		}
	})

	t.Run("initial_candidate_preserves_post_header_boundary_at_overflow", func(t *testing.T) {
		// Overflow occurs right at the closing "-----" of the BEGIN header
		// (e.g. preceded by an oversized exact credential or token so the PEM
		// header completes right at the overflow boundary). The immediate next
		// chunk starts with "END PRIVATE KEY-----" (no leading dashes): it must
		// NOT close the block using the BEGIN header's own closing dashes.
		reg := NewRegistry()
		prefixCred := "cred-" + strings.Repeat("p", MaxStreamCandidateBytes+16) + "-----BEGIN PRIVATE KEY-----"
		if err := reg.Replace([]string{prefixCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_INITIAL_PEM_POST_HEADER_SECRET"
		out1, _ := s.Feed([]byte(prefixCred))
		out2, _ := s.Feed([]byte("END PRIVATE KEY-----\n" + canary + "\n-----END PRIVATE KEY----- SAFE_AFTER_INIT_PEM"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("initial PEM tracker seeded pre-header closing dashes and leaked %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_INIT_PEM") {
			t.Fatalf("safe text after initial PEM block was not emitted: %q", full)
		}
	})

	t.Run("pending_bytes_includes_provisional_probe_buffer", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("m", MaxStreamCandidateBytes+32) + "https"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		_, _ = s.Feed([]byte(oversizedCred))
		// Feed ":/" which extends the tentative URI opener into probeBuf
		// while leaving s.pending empty.
		_, _ = s.Feed([]byte(":/"))
		if got := s.PendingBytes(); got != 2 {
			t.Fatalf("PendingBytes() with 2 bytes in probeBuf = %d, want 2", got)
		}
		// Disprove the opener (trailing space avoids URI scheme suffixHold) and
		// confirm all bytes are emitted and PendingBytes drops to 0.
		out, _ := s.Feed([]byte(" safe "))
		if string(out) != ":/ safe " {
			t.Fatalf("disproven probe emitted %q, want %q", string(out), ":/ safe ")
		}
		if got := s.PendingBytes(); got != 0 {
			t.Fatalf("PendingBytes() after disproven probe = %d, want 0", got)
		}
	})
}
