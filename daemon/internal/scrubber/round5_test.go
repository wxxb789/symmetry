package scrubber

import (
	"strings"
	"testing"
	"time"
)

// TestStreamScrubberOverflowDualURIPhasesAndSplitPEMHeader covers R5 P1-2:
//  1. When an outer URI is already in post-'@' phase (accepts '/') and a later
//     URI inside the same oversized span is still in pre-'@' phase (stops at
//     '/') at overflow, both phases must be tracked independently so a '/' in
//     the outer URI's path cannot terminate the outer URI and leak its tail.
//  2. When a PEM private-key header starts near the end of an already-oversized
//     span and is split across the overflow chunk boundary (e.g. "-----BEGIN "
//     before overflow and "RSA PRIVATE KEY-----\n<body-canary>\n-----END RSA
//     PRIVATE KEY-----" after overflow), the pending PEM detector must promote
//     to active end-marker tracking and withhold the entire private key body
//     even after the outer detector ends.
func TestStreamScrubberOverflowDualURIPhasesAndSplitPEMHeader(t *testing.T) {
	t.Run("outer_post_at_uri_with_inner_pre_at_uri_across_overflow", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		outerTailCanary := "CANARY_OUTER_URI_PATH_TAIL_SECRET"
		// Outer URI enters post-'@' phase and stays open past 4 KiB; inside its
		// path right before the overflow boundary, an inner "http://user:pass"
		// starts in pre-'@' authority phase. Next chunk immediately has '/'
		// which ends the inner authority, followed by outerTailCanary.
		chunk1 := "https://u:p@outer.example.test/" +
			strings.Repeat("x", MaxStreamCandidateBytes+64) +
			"http://inneruser:innerpass"
		chunk2 := "/" + outerTailCanary + " SAFE_AFTER_DUAL_URI"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, outerTailCanary) {
			t.Fatalf("dual-phase URI overflow leaked outer URI path tail %q: %q", outerTailCanary, full)
		}
		if !strings.Contains(full, WithheldSpanPlaceholder) {
			t.Fatalf("missing withheld placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER_DUAL_URI") {
			t.Fatalf("safe text after dual URI end was not emitted: %q", full)
		}
	})

	t.Run("partial_pem_header_split_at_overflow_promotes_to_end_marker", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		pemBodyCanary := "CANARY_SPLIT_PEM_BODY_NEVER_LEAK"
		// An oversized token/URI span contains the start of a PEM header right
		// at the overflow boundary ("-----BEGIN RSA "). In chunk2 the header
		// finishes ("PRIVATE KEY-----\n") and the outer token ends at the space
		// or newline, while the PEM body continues until END marker.
		chunk1 := "sk-ant-" + strings.Repeat("a", MaxStreamCandidateBytes+64) + "-----BEGIN RSA"
		chunk2 := " PRIVATE KEY-----\n" + pemBodyCanary + "\n-----END RSA PRIVATE KEY----- SAFE_AFTER_SPLIT_PEM"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, pemBodyCanary) {
			t.Fatalf("split PEM header at overflow leaked PEM body %q: %q", pemBodyCanary, full)
		}
		if !strings.Contains(full, WithheldSpanPlaceholder) {
			t.Fatalf("missing withheld placeholder: %q", full)
		}
		if !strings.Contains(full, "SAFE_AFTER_SPLIT_PEM") {
			t.Fatalf("safe text after split PEM end was not emitted: %q", full)
		}
	})

	t.Run("partial_pem_header_exact_begin_prefix_at_overflow", func(t *testing.T) {
		s := NewStreamScrubber(nil)
		pemBodyCanary := "CANARY_EXACT_BEGIN_SPLIT_BODY"
		// Split immediately after "-----BEGIN" (before space and label).
		chunk1 := "sk-proj-" + strings.Repeat("b", MaxStreamCandidateBytes+64) + "-----BEGIN"
		chunk2 := " EC PRIVATE KEY-----\n" + pemBodyCanary + "\n-----END EC PRIVATE KEY----- SAFE_AFTER_EC_PEM"

		out1, _ := s.Feed([]byte(chunk1))
		out2, _ := s.Feed([]byte(chunk2))
		out3, _ := s.FlushIncomplete()
		full := string(out1) + string(out2) + string(out3)
		if strings.Contains(full, pemBodyCanary) {
			t.Fatalf("exact -----BEGIN split leaked PEM body %q: %q", pemBodyCanary, full)
		}
		if !strings.Contains(full, "SAFE_AFTER_EC_PEM") {
			t.Fatalf("safe text after EC PEM end was not emitted: %q", full)
		}
	})
}

// TestStreamScrubberWithheldLargeChunkLinearTime covers R5 P2-5:
// feeding a large second chunk into an already-withheld span must run in
// linear time (compact once per chunk) rather than quadratic O(n^2) per-byte
// copy behavior.
func TestStreamScrubberWithheldLargeChunkLinearTime(t *testing.T) {
	s := NewStreamScrubber(nil)
	chunk1 := "https://user:" + strings.Repeat("a", MaxStreamCandidateBytes+64)
	if _, _ = s.Feed([]byte(chunk1)); s.withheld == nil {
		t.Fatal("expected stream scrubber to enter withheld state")
	}
	// 512 KiB continuation chunk: with O(n^2) byte-by-byte shifting this would
	// perform ~130 GB of memory traffic and take seconds/minutes; with O(n)
	// single compaction it finishes in a few milliseconds.
	largeCont := strings.Repeat("b", 512*1024) + "@host.example.test/tail SAFE_AFTER_LARGE"
	start := time.Now()
	out, _ := s.Feed([]byte(largeCont))
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("withheld large chunk took %v, expected linear-time O(n) processing", elapsed)
	}
	flushOut, _ := s.FlushIncomplete()
	full := string(out) + string(flushOut)
	if strings.Contains(full, "host.example.test") {
		t.Fatalf("large withheld chunk leaked URI host: %q", full)
	}
	if !strings.Contains(full, "SAFE_AFTER_LARGE") {
		t.Fatalf("safe text after large withheld chunk not emitted: %q", full)
	}
}
