package codex_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

// labels names each turn by its canonical entry id, or "event:<text>" for a
// message published from its event alone.
func labels(drafts []collector.TurnDraft) []string {
	var out []string
	for _, draft := range drafts {
		if draft.NativeEntryID == "" {
			out = append(out, "event:"+draft.Content)
		} else {
			out = append(out, draft.NativeEntryID)
		}
	}
	return out
}

// A canonical message and its event mirror are one turn. Each case lists the
// records appended before every poll and the turns that poll publishes.
func TestEventMirrorsCanonicalMessageExactlyOnce(t *testing.T) {
	t.Parallel()
	type poll struct {
		records []string
		want    []string
	}
	ok := func(id string) string { return canonical("assistant", id, "ok") }
	okEvent := event("assistant", "ok")
	cases := []struct {
		name  string
		polls []poll
	}{
		{"canonical then event", []poll{{[]string{ok("m1"), okEvent}, []string{"m1"}}}},
		{"event then canonical keeps the canonical id", []poll{{[]string{okEvent, ok("m1")}, []string{"m1"}}}},
		{"each canonical absorbs one event", []poll{{[]string{ok("m1"), ok("m2"), okEvent, okEvent}, []string{"m1", "m2"}}}},
		{"mirrors arriving later", []poll{
			{[]string{ok("m1"), ok("m2")}, []string{"m1", "m2"}},
			{[]string{okEvent, okEvent}, nil},
		}},
		{"an extra event is its own turn", []poll{{[]string{okEvent, ok("m1"), okEvent}, []string{"m1", "event:ok"}}}},
		{"distinct canonicals are kept", []poll{{
			[]string{canonical("assistant", "m1", "one"), canonical("assistant", "m2", "two"), event("assistant", "two")},
			[]string{"m1", "m2"},
		}}},
		{"a published event absorbs one later canonical", []poll{
			{[]string{okEvent}, []string{"event:ok"}},
			{[]string{ok("m1")}, nil},
			{[]string{ok("m2")}, []string{"m2"}},
		}},
		{"published credit ends with its turn", []poll{
			{[]string{okEvent}, []string{"event:ok"}},
			{[]string{turnContext("t2", "m"), ok("m1")}, []string{"m1"}},
		}},
		{"canonical credit ends with its turn", []poll{
			{[]string{ok("m1")}, []string{"m1"}},
			{[]string{`{"type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`, okEvent}, []string{"event:ok"}},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			reader := adaptertest.Open(t, codex.Collector(), "c1", meta, turnContext("t1", "gpt-x"))
			for i, step := range c.polls {
				reader.Append(step.records...)
				if got := labels(reader.Poll().Turns); !slices.Equal(got, step.want) {
					t.Fatalf("poll %d = %q, want %q", i+1, got, step.want)
				}
			}
		})
	}
}

// An event that ends a page waits for its canonical on the next one, without
// persisting its text.
func TestEventAtPageEndPairsAcrossPolls(t *testing.T) {
	t.Parallel()
	firstPage := slices.Concat(
		[]string{meta, turnContext("t1", "gpt-x")},
		adaptertest.Repeat(noise, adaptertest.PageLines-3),
		[]string{event("user", "across-page")},
	)
	cases := []struct {
		name string
		next []string
		want []string
	}{
		{"canonical follows", []string{canonical("user", "canon", "across-page")}, []string{"canon"}},
		{"nothing follows", []string{noise}, []string{"event:across-page"}},
		{"published before later drafts", []string{canonical("assistant", "next", "next")}, []string{"event:across-page", "next"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			reader := adaptertest.Open(t, codex.Collector(), "c1", slices.Concat(firstPage, c.next)...)
			page1 := reader.Poll()
			if !page1.More || len(page1.Turns) != 0 {
				t.Fatalf("page 1 = more:%v turns:%v", page1.More, page1.Turns)
			}
			if state, err := json.Marshal([]any{page1.Continuation, page1.Deferred}); err != nil || strings.Contains(string(state), "across-page") {
				t.Fatalf("cursor state holds transcript text (err %v): %s", err, state)
			}
			page2 := reader.Poll()
			if got := labels(page2.Turns); !slices.Equal(got, c.want) {
				t.Fatalf("page 2 = %q, want %q", got, c.want)
			}
			if c.want[0] != "canon" {
				if page2.Turns[0].Model != "gpt-x" {
					t.Errorf("model = %q", page2.Turns[0].Model)
				}
				// The published event absorbs its late canonical once.
				reader.Append(canonical("user", "late", "across-page"))
				if late := reader.Poll().Turns; len(late) != 0 {
					t.Fatalf("late canonical republished: %v", late)
				}
			}
		})
	}
}
