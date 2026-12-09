package scrubber

import (
	"fmt"
	"strings"
	"testing"
)

// TestStreamScrubberRound7OverflowOverlapAndBoundedPEM covers R7 P1-1, P1-2, and P2-3:
//  1. P1-1: a COMPLETED oversized exact credential ending in a proper prefix of
//     "-----BEGIN" must carry partial opener state across the closed-oversize
//     boundary so a PEM key body starting in the next feed is still withheld.
//  2. P1-2: a COMPLETED (or open) oversized exact credential ending in a valid
//     URI scheme (e.g. "https") BEFORE the first ":" of "://" must retain
//     uriSchemeOpen at the withheld/normal boundary so "://user:pass@host" in
//     the next feed is withheld, while safe non-URI delimiters/text after the
//     scheme are still emitted once disproven.
//  3. P2-3: repeated identical PEM headers coalesce into one end-marker
//     tracker, and >maxWithheldPEMTrackers distinct unclosed PEM headers
//     transition fail-closed into bounded overflow state rather than growing
//     unboundedly or dropping trackers.
func TestStreamScrubberRound7OverflowOverlapAndBoundedPEM(t *testing.T) {
	t.Run("closed_oversized_exact_cred_ending_in_partial_pem_opener", func(t *testing.T) {
		for _, splitAt := range []int{1, 3, 5, 8, 9} {
			prefix := "-----BEGIN"[:splitAt]
			suffix := "-----BEGIN"[splitAt:]
			t.Run("split_"+prefix, func(t *testing.T) {
				reg := NewRegistry()
				// Exact credential > MaxStreamCandidateBytes that COMPLETES at
				// the end of chunk1 (no longer open!) and ends in prefix.
				oversizedCred := "cred-" + strings.Repeat("q", MaxStreamCandidateBytes+32) + prefix
				if err := reg.Replace([]string{oversizedCred}); err != nil {
					t.Fatalf("Replace() error = %v", err)
				}
				s := NewStreamScrubber(reg)
				canary := "CANARY_CLOSED_OVERSIZE_PEM_BODY_SECRET"
				chunk1 := oversizedCred
				chunk2 := suffix + " RSA PRIVATE KEY-----\n" + canary + "\n-----END RSA PRIVATE KEY----- SAFE_AFTER_CLOSED_PEM"

				out1, _ := s.Feed([]byte(chunk1))
				out2, _ := s.Feed([]byte(chunk2))
				out3, _ := s.FlushIncomplete()
				full := string(out1) + string(out2) + string(out3)
				if strings.Contains(full, canary) {
					t.Fatalf("closed oversized exact cred ending in %q leaked PEM body %q: %q", prefix, canary, full)
				}
				if !strings.Contains(full, WithheldSpanPlaceholder) {
					t.Fatalf("missing withheld placeholder: %q", full)
				}
				if !strings.Contains(full, "SAFE_AFTER_CLOSED_PEM") {
					t.Fatalf("safe text after PEM end was not emitted: %q", full)
				}
			})
		}
	})

	t.Run("closed_oversized_exact_cred_ending_in_uri_scheme_before_colon", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("r", MaxStreamCandidateBytes+32) + "https"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_URI_SCHEME_BOUNDARY_PASS"
		// Chunk 1 finishes the oversized exact credential right at "https".
		out1, _ := s.Feed([]byte(oversizedCred))
		// Chunk 2 supplies "://user:<canary>@host.example/path" starting at ':'.
		out2, _ := s.Feed([]byte("://user:" + canary + "@host.example/path SAFE_AFTER_URI"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("closed oversized cred ending in 'https' leaked URI userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, WithheldSpanPlaceholder) {
			t.Fatalf("missing withheld placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER_URI") {
			t.Fatalf("safe text after URI was not emitted: %q", full)
		}
	})

	t.Run("open_oversized_exact_cred_finishing_on_uri_scheme_before_colon", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("u", MaxStreamCandidateBytes+32) + "https"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_OPEN_TO_CLOSED_URI_PASS"
		// Chunk 1 leaves exact cred open at "...http".
		out1, _ := s.Feed([]byte(oversizedCred[:len(oversizedCred)-1]))
		// Chunk 2 finishes exact cred on 's', then immediately starts "://user:pass@host".
		out2, _ := s.Feed([]byte("s://user:" + canary + "@host.example/p SAFE_OPEN_URI"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("open oversized cred finishing on 'https' leaked URI userinfo %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_OPEN_URI") {
			t.Fatalf("safe text after URI was not emitted: %q", full)
		}
	})

	t.Run("uri_scheme_probe_disproven_emits_safe_text_without_dropping_bytes", func(t *testing.T) {
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("s", MaxStreamCandidateBytes+32) + "https"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		out1, _ := s.Feed([]byte(oversizedCred))
		// Follows with ": not a uri" -> ':' probed, then ' ' disproves "://",
		// so ": not a uri" must be emitted cleanly rather than dropped.
		out2, _ := s.Feed([]byte(": not a uri SAFE_TEXT"))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if !strings.Contains(full, ": not a uri SAFE_TEXT") {
			t.Fatalf("disproven URI probe dropped safe text: %q", full)
		}
	})

	t.Run("repeated_inner_pem_headers_coalesce_to_single_tracker", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		chunk1 := "sk-ant-" + strings.Repeat("a", MaxStreamCandidateBytes+64)
		out1, _ := s.Feed([]byte(chunk1))
		// Feed 40 identical RSA PRIVATE KEY headers without END markers.
		var repeated strings.Builder
		for i := range 40 {
			repeated.WriteString(fmt.Sprintf("-----BEGIN RSA PRIVATE KEY-----\nCANARY_REP_%d\n", i))
		}
		out2, _ := s.Feed([]byte(repeated.String()))
		if s.withheld == nil {
			t.Fatal("expected scrubber to remain withheld while PEM is open")
		}
		if s.withheld.pemOverflow {
			t.Fatal("repeated identical PEM labels should coalesce rather than trigger pemOverflow")
		}
		if len(s.withheld.pems) != 1 {
			t.Fatalf("expected 1 coalesced PEM tracker, got %d", len(s.withheld.pems))
		}
		out3, _ := s.Feed([]byte("-----END RSA PRIVATE KEY----- SAFE_COALESCED"))
		out4, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3) + string(out4)
		if strings.Contains(full, "CANARY_REP_") {
			t.Fatalf("coalesced PEM body leaked: %q", full)
		}
		if !strings.Contains(full, "SAFE_COALESCED") {
			t.Fatalf("safe text after coalesced PEM end was not emitted: %q", full)
		}
	})

	t.Run("many_distinct_unclosed_pem_headers_cap_and_fail_closed", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		chunk1 := "sk-ant-" + strings.Repeat("b", MaxStreamCandidateBytes+64)
		out1, _ := s.Feed([]byte(chunk1))
		// Feed > maxWithheldPEMTrackers distinct unclosed PEM labels.
		var distinct strings.Builder
		for i := range maxWithheldPEMTrackers + 10 {
			distinct.WriteString(fmt.Sprintf("-----BEGIN K%02d PRIVATE KEY-----\nCANARY_DIST_%02d\n", i, i))
		}
		out2, _ := s.Feed([]byte(distinct.String()))
		if s.withheld == nil {
			t.Fatal("expected scrubber to stay withheld after PEM tracker cap overflow")
		}
		if !s.withheld.pemOverflow {
			t.Fatal("expected pemOverflow=true after exceeding maxWithheldPEMTrackers distinct PEMs")
		}
		if len(s.withheld.pems) != 0 {
			t.Fatalf("expected pems slice cleared on pemOverflow, got len=%d", len(s.withheld.pems))
		}
		// Subsequent feeds (even with END markers for some labels) stay withheld
		// fail-closed until flush/shutdown so no unresolved tail can leak.
		out3, _ := s.Feed([]byte("-----END K00 PRIVATE KEY-----\nCANARY_AFTER_OVERFLOW"))
		out4, _ := s.FlushOnShutdown()
		full := string(out1) + string(out2) + string(out3) + string(out4)
		if strings.Contains(full, "CANARY_DIST_") || strings.Contains(full, "CANARY_AFTER_OVERFLOW") {
			t.Fatalf("fail-closed PEM overflow leaked secret material: %q", full)
		}
	})
}
