package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

// A terminal-transition payload must stay inside the 4 MiB journal limit even
// when the failing error text is large and JSON-escaped. Without the durable
// bound, a 1 MiB `<`-only error escapes to over 5 MiB and the retry loop can
// never persist the terminal state.
func TestQueueFailureBoundsDurableErrorCopyWithinJournalLimit(t *testing.T) {
	store, key := claimedStore(t)
	defer store.Close()

	seed := json.RawMessage(`"` + strings.Repeat("x", 3<<20) + `"`)
	if _, err := store.QueueNextEvent(key, protocol.RunEvent{
		EventID:    "capacity-seed",
		Kind:       "output",
		OccurredAt: time.Now().UTC(),
		Payload:    seed,
	}); err != nil {
		t.Fatalf("seed near-limit journal: %v", err)
	}

	daemon := &daemon{
		store:   store,
		log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
		options: options{newID: ids()},
	}
	cause := errors.New(strings.Repeat("<", 1<<20))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	daemon.queueFailure(ctx, key, "terminal_capacity", cause)
	if err := ctx.Err(); err != nil {
		t.Fatal("terminal transition did not persist before the context deadline")
	}

	// LoadJournal enforces the same 4 MiB read limit as the durable writer.
	journal, err := store.LoadJournal(key)
	if err != nil {
		t.Fatalf("LoadJournal() after bounded terminal payload: %v", err)
	}
	if journal.LocalState != "terminal_pending" || journal.TerminalState != "failed" {
		t.Fatalf("journal state = %q/%q, want terminal_pending/failed", journal.LocalState, journal.TerminalState)
	}
	if len(journal.PendingTransitions) != 1 || journal.PendingTransitions[0].State != "failed" {
		t.Fatalf("pending transitions = %#v", journal.PendingTransitions)
	}
	var payload map[string]string
	if err := json.Unmarshal(journal.PendingTransitions[0].Payload, &payload); err != nil {
		t.Fatalf("decode terminal payload: %v", err)
	}
	durable := payload["error"]
	if len(durable) > maxDurableErrorBytes {
		t.Fatalf("durable error copy = %d bytes, want at most %d", len(durable), maxDurableErrorBytes)
	}
	if !utf8.ValidString(durable) {
		t.Fatal("durable error copy is not valid UTF-8")
	}
	if !strings.Contains(durable, "...[truncated ") || !strings.HasSuffix(durable, " bytes]") {
		t.Fatalf("durable error copy (len %d) has no truncation marker", len(durable))
	}
	if len(durable) >= len(cause.Error()) {
		t.Fatalf("durable error copy = %d bytes, want shorter than the %d-byte cause", len(durable), len(cause.Error()))
	}
	if payload["stage"] != "terminal_capacity" || payload["summary"] != "daemon failed during terminal_capacity" {
		t.Fatalf("terminal payload markers = %#v", payload)
	}
}

func TestBoundDurableErrorTextKeepsThePrefixAcrossUnusualBytes(t *testing.T) {
	multibyte := strings.Repeat("a", maxDurableErrorBytes-65) + strings.Repeat("€", 40)
	got := boundDurableErrorText(multibyte)
	if !utf8.ValidString(got) {
		t.Fatal("boundDurableErrorText() split a multibyte rune")
	}
	if len(got) > maxDurableErrorBytes || !strings.Contains(got, "...[truncated ") {
		t.Fatalf("boundDurableErrorText(multibyte) length = %d, marker missing or over budget", len(got))
	}

	// An invalid continuation-byte run must not send the walk-back across the
	// whole prefix; at most one rune is given up.
	invalid := strings.Repeat("a", maxDurableErrorBytes-4096) + strings.Repeat("\x80", 8192)
	got = boundDurableErrorText(invalid)
	if len(got) > maxDurableErrorBytes {
		t.Fatalf("boundDurableErrorText(invalid) length = %d, want at most %d", len(got), maxDurableErrorBytes)
	}
	if len(got) < maxDurableErrorBytes-200 {
		t.Fatalf("boundDurableErrorText(invalid) collapsed the valid prefix to %d bytes", len(got))
	}
}

func TestNativeTerminalPayloadBoundsEveryDiagnosticField(t *testing.T) {
	large := strings.Repeat("<", 1<<20)
	stateName, payload := nativeTerminalPayload(harness.TaskResult{
		Summary:  large,
		Semantic: &protocol.TaskResult{},
		Process: execution.Result{
			SinkError:   errors.New(large),
			OutputError: errors.New(strings.Repeat("&", 1<<20)),
		},
	}, nil, nil, nil)
	if stateName != "failed" {
		t.Fatalf("nativeTerminalPayload() state = %q, want failed", stateName)
	}
	if _, present := payload["task_result"]; present {
		t.Fatal("invalid task_result was embedded in the durable payload")
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal native terminal payload: %v", err)
	}
	if len(encoded) > 512<<10 {
		t.Fatalf("native terminal payload = %d bytes, want at most %d", len(encoded), 512<<10)
	}
	for _, key := range []string{"summary", "sink_error", "output_error", "error"} {
		value, ok := payload[key].(string)
		if !ok {
			t.Fatalf("native terminal payload %q = %#v, want a string", key, payload[key])
		}
		if len(value) > maxDurableErrorBytes {
			t.Fatalf("native terminal payload %q = %d bytes, want at most %d", key, len(value), maxDurableErrorBytes)
		}
		if !strings.Contains(value, "...[truncated ") {
			t.Fatalf("native terminal payload %q has no truncation marker", key)
		}
	}
}
