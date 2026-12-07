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
