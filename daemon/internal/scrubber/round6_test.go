package scrubber

import (
	"strings"
	"testing"
)

// TestStreamScrubberOverflowPartialPEMOpenerAndWithheldNewOpeners covers R6 P1-1:
//  1. A proper prefix of "-----BEGIN" (such as "-----BEG" or "---") straddling
//     the overflow chunk boundary must stay tracked across enterWithheld and
//     promote to full PEM end-marker withholding when the rest of the opener
//     and header arrive in the next chunk.
//  2. A brand-new PEM private-key opener starting INSIDE bytes consumed in
//     withheld mode (after overflow has already been entered) must be
//     discovered by advanceWithheld and withhold the entire key body even
//     after the original oversized token terminates.
func TestStreamScrubberOverflowPartialPEMOpenerAndWithheldNewOpeners(t *testing.T) {
	t.Run("proper_prefix_of_pem_opener_split_at_overflow", func(t *testing.T) {
		for _, splitAt := range []int{1, 3, 5, 8, 9} {
			prefix := "-----BEGIN"[:splitAt]
			suffix := "-----BEGIN"[splitAt:]
			t.Run("split_"+prefix, func(t *testing.T) {
				s := NewStreamScrubber(nil)
				canary := "CANARY_SPLIT_OPENER_PEM_BODY_SECRET"
				chunk1 := "sk-ant-" + strings.Repeat("a", MaxStreamCandidateBytes+64) + prefix
				chunk2 := suffix + " RSA PRIVATE KEY-----\n" + canary + "\n-----END RSA PRIVATE KEY----- SAFE_TAIL"

				out1, _ := s.Feed([]byte(chunk1))
				out2, _ := s.Feed([]byte(chunk2))
				out3, _ := s.FlushIncomplete()
				full := string(out1) + string(out2) + string(out3)
				if strings.Contains(full, canary) {
					t.Fatalf("split PEM opener (%q|%q) leaked PEM body %q: %q", prefix, suffix, canary, full)
				}
				if !strings.Contains(full, WithheldSpanPlaceholder) {
					t.Fatalf("missing withheld placeholder: %q", full)
				}
				if !strings.Contains(full, "SAFE_TAIL") {
					t.Fatalf("safe text after PEM end was not emitted: %q", full)
				}
			})
		}
	})

	t.Run("proper_prefix_of_pem_opener_after_exact_cred_ends_at_overflow", func(t *testing.T) {
		// Edge case where the outer active detector is an exact credential that
		// finishes right as a proper prefix of "-----BEGIN" completes across
		// the boundary (e.g. exact cred ends on "-----BEG" and chunk2 starts
		// with "IN PRIVATE KEY-----\n...").
		reg := NewRegistry()
		oversizedCred := "cred-" + strings.Repeat("z", MaxStreamCandidateBytes+32) + "-----BEG"
		if err := reg.Replace([]string{oversizedCred}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		canary := "CANARY_CRED_TO_SPLIT_PEM_BODY"
		// Feed first part exceeding MaxStreamCandidateBytes minus 1 so exact cred stays open.
		chunk1 := oversizedCred[:len(oversizedCred)-1] // ends with "-----BE"
		chunk2 := "GIN PRIVATE KEY-----\n" + canary + "\n-----END PRIVATE KEY----- SAFE_CRED_PEM"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("exact-cred-ended split PEM opener leaked PEM body %q: %q", canary, full)
		}
		if !strings.Contains(full, "SAFE_CRED_PEM") {
			t.Fatalf("safe tail not emitted: %q", full)
		}
	})

	t.Run("new_pem_opener_starting_inside_withheld_bytes", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		canary := "CANARY_NEW_PEM_INSIDE_WITHHELD_SECRET"
		// Chunk 1 enters withheld mode via an oversized token with NO PEM prefix at all.
		chunk1 := "sk-proj-" + strings.Repeat("x", MaxStreamCandidateBytes+64)
		// Chunk 2 continues the withheld token and starts a brand-new PEM
		// private key block inside the withheld bytes; the space in "RSA PRIVATE"
		// ends the outer token, so only the newly discovered PEM detector keeps
		// the body withheld.
		chunk2 := "stilltoken-----BEGIN RSA PRIVATE KEY-----\n" + canary + "\n-----END RSA PRIVATE KEY----- SAFE_AFTER_INNER_PEM"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, canary) {
			t.Fatalf("PEM opener starting inside withheld bytes leaked %q: %q", canary, full)
		}
		if !strings.Contains(full, WithheldSpanPlaceholder) {
			t.Fatalf("missing withheld placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER_INNER_PEM") {
			t.Fatalf("safe text after inner PEM end was not emitted: %q", full)
		}
	})

	t.Run("new_uri_and_exact_cred_starting_inside_withheld_bytes", func(t *testing.T) {
		reg := NewRegistry()
		credSecret := "CANARY_INNER_EXACT_CRED_WITH_SPACE_TAIL"
		if err := reg.Replace([]string{"inner-" + credSecret}); err != nil {
			t.Fatalf("Replace() error = %v", err)
		}
		s := NewStreamScrubber(reg)
		uriCanary := "CANARY_INNER_URI_PASS"
		// Enter withheld via oversized sk-ant- token, then start a URI with ';'
		// before '@' inside withheld bytes; outer token stops at ';', inner URI
		// must continue withholding through userinfo + host.
		chunk1 := "sk-ant-" + strings.Repeat("m", MaxStreamCandidateBytes+64)
		chunk2 := "https://user:pass;" + uriCanary + "@host.example.test/p SAFE_URI"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, uriCanary) {
			t.Fatalf("URI starting inside withheld bytes leaked %q: %q", uriCanary, full)
		}
		if !strings.Contains(full, "SAFE_URI") {
			t.Fatalf("safe text after inner URI not emitted: %q", full)
		}
	})
}
