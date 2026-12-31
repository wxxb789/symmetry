package egress_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestStreamNeverEmitsPartOfASecretSplitAcrossChunks(t *testing.T) {
	t.Parallel()
	stream, err := newBoundary(t).NewStream()
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	steps := []struct{ chunk, emitted string }{
		{"the tool printed sk-", "the tool printed "},
		{"ant-canary-0123", ""},
		{"456789abcdef and then stopped", "[REDACTED:ANTHROPIC_KEY] and then stopped"},
	}
	var emitted string
	for _, step := range steps {
		out, _, err := stream.Delta([]byte(step.chunk))
		if err != nil {
			t.Fatalf("Delta(%q): %v", step.chunk, err)
		}
		emitted += string(out)
	}
	tail, _, err := stream.Close(false)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	emitted += string(tail)

	want := steps[0].emitted + steps[2].emitted
	if emitted != want || stream.Pending() != 0 || stream.Total().RedactedCount != 1 {
		t.Fatalf("emitted %q pending %d total %+v, want %q", emitted, stream.Pending(), stream.Total(), want)
	}
}

func TestStreamShutdownCloseWithholdsAnUnresolvedSpan(t *testing.T) {
	t.Parallel()
	stream, err := newBoundary(t).NewStream()
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	out, _, err := stream.Delta([]byte("-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXk"))
	if err != nil || len(out) != 0 || stream.Pending() == 0 {
		t.Fatalf("Delta = %q, %v, pending %d; want the span held", out, err, stream.Pending())
	}
	tail, stats, err := stream.Close(true)
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if string(tail) != scrubber.WithheldSpanPlaceholder || stats.WithheldSpans != 1 || stream.Pending() != 0 {
		t.Fatalf("Close = %q %+v pending %d", tail, stats, stream.Pending())
	}
}
