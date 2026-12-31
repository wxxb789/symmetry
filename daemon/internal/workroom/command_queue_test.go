package workroom

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func push(t *testing.T, q *commandQueue, command map[string]any) {
	t.Helper()
	if err := q.push(marshal(command)); err != nil {
		t.Fatal(err)
	}
}

// drain pops every queued command without completing it and returns their ids.
func drain(t *testing.T, q *commandQueue) []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ids []string
	for {
		raw, ok := q.pop(ctx)
		if !ok {
			return ids
		}
		var command Command
		if err := json.Unmarshal(raw, &command); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, command.ID)
	}
}

func TestCommandQueueDeduplicatesUntilCompletion(t *testing.T) {
	t.Parallel()
	q := newCommandQueue()
	once := []string{commandUUID(1)}

	push(t, q, abortCommand(1))
	push(t, q, abortCommand(1))
	if got := drain(t, q); !slices.Equal(got, once) {
		t.Fatalf("queued duplicate: %q", got)
	}
	push(t, q, abortCommand(1))
	if got := drain(t, q); len(got) != 0 {
		t.Fatalf("executing duplicate was admitted: %q", got)
	}
	q.complete(commandUUID(1))
	push(t, q, abortCommand(1))
	if got := drain(t, q); !slices.Equal(got, once) {
		t.Fatalf("completed command was not re-admitted: %q", got)
	}
}

func TestCommandQueueCapsAndAsksForAPullOnlyOnceHalfDrained(t *testing.T) {
	t.Parallel()
	q := newCommandQueue()
	for n := int64(1); n <= maxCommandQueueSize; n++ {
		push(t, q, abortCommand(n))
	}
	if q.deferredPullReady() {
		t.Fatal("pull requested without overflow")
	}
	push(t, q, abortCommand(maxCommandQueueSize+1))

	ctx := context.Background()
	for range maxCommandQueueSize/2 - 1 {
		q.pop(ctx)
	}
	if q.deferredPullReady() {
		t.Fatal("pull requested above half capacity")
	}
	q.pop(ctx)
	if !q.deferredPullReady() {
		t.Fatal("no pull requested at half capacity")
	}
	if got := drain(t, q); len(got) != maxCommandQueueSize/2 || slices.Contains(got, commandUUID(maxCommandQueueSize+1)) {
		t.Fatalf("overflowed command was queued: %d left", len(got))
	}
	// The dropped command was never marked seen, so a pull can deliver it.
	push(t, q, abortCommand(maxCommandQueueSize+1))
	if got := drain(t, q); len(got) != 1 {
		t.Fatalf("dropped command could not be delivered again: %q", got)
	}
}

func TestQuarantinePurgesOnlyReferencingCommands(t *testing.T) {
	t.Parallel()
	q := newCommandQueue()
	push(t, q, steerCommand(1, 7, "covers the sequence"))
	push(t, q, steerCommand(2, 8, "names "+eventUUID(7)))
	push(t, q, steerCommand(3, 8, "unrelated"))

	if removed := q.purgeQuarantined(7, eventUUID(7)); removed != 2 {
		t.Fatalf("removed = %d", removed)
	}
	if got, want := drain(t, q), []string{commandUUID(3)}; !slices.Equal(got, want) {
		t.Fatalf("remaining = %q, want %q", got, want)
	}
}
