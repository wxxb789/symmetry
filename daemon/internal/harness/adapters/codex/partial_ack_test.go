package codex_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

func events(prefix string, n, size int) (records, texts []string) {
	for i := 1; i <= n; i++ {
		text := fmt.Sprintf("%s-%03d", prefix, i)
		text += strings.Repeat("x", max(0, size-len(text)))
		texts = append(texts, text)
		records = append(records, event("assistant", text))
	}
	return records, texts
}

// Unmatched events flush in bulk at a turn boundary or end of file. When the
// second batch of that flush fails and the binding is then revoked, the resumed
// scan uploads only what was never acknowledged.
func TestBulkFallbackFlushResumesAfterPartialAck(t *testing.T) {
	t.Parallel()
	heavy, heavyTexts := events("heavy", 70, 31<<10)
	paged, pagedTexts := events("paged", 101, 0)
	late, lateTexts := events("late", 101, 0)
	credit, creditTexts := events("carried", 1, 0)
	var canonicals, canonicalTexts []string
	for i := range 99 {
		text := fmt.Sprintf("canonical-%02d", i)
		canonicals = append(canonicals, canonical("assistant", text, text))
		canonicalTexts = append(canonicalTexts, text)
	}
	cases := []struct {
		name string
		// acked is uploaded before the flush under test.
		acked   []string
		records []string
		// late is appended after the failed upload.
		late   []string
		want   []string
		models map[string]string
	}{
		{
			name:    "over the byte cap at a turn boundary",
			records: append(slices.Clone(heavy), `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`),
			want:    heavyTexts,
		},
		{
			name:    "queued on an earlier page",
			records: slices.Concat(paged, adaptertest.Repeat(noise, adaptertest.PageLines), []string{turnContext("t2", "model-b")}),
			want:    pagedTexts,
		},
		{
			name:    "behind a canonical draft",
			records: append(slices.Clone(late), canonical("assistant", "other", "other")),
			want:    append([]string{"other"}, lateTexts...),
		},
		{
			name:  "with a mirror consumed before a model change",
			acked: []string{event("assistant", "seen")},
			records: slices.Concat(late, []string{
				canonical("assistant", "seen", "seen"),
				turnContext("t2", "model-b"),
				canonical("assistant", "next", "next"),
			}),
			want:   slices.Concat([]string{"seen"}, lateTexts, []string{"next"}),
			models: map[string]string{lateTexts[100]: "model-a", "next": "model-b"},
		},
		{
			// The carried event and the already published "seen" are each
			// credited once, so the second same-text canonical still uploads.
			name:  "with published credit across pages",
			acked: []string{event("assistant", "seen")},
			records: slices.Concat(
				adaptertest.Repeat(noise, adaptertest.PageLines-1), credit, canonicals,
				[]string{canonical("assistant", "mirror", "seen"), canonical("assistant", "distinct", "seen")},
			),
			// The carried event's mirror arrives after the failure, so only the
			// acknowledged cursor state can suppress it.
			late: []string{canonical("assistant", "carried-mirror", creditTexts[0])},
			want: slices.Concat([]string{"seen"}, creditTexts, canonicalTexts, []string{"seen"}),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := root + "/rollout.jsonl"
			adaptertest.Write(t, path, append([]string{meta, turnContext("t1", "model-a")}, c.acked...)...)
			engine := adaptertest.NewEngine(t, codex.Collector(), root)
			engine.MustSync()

			engine.FailUpload = 2
			if len(c.acked) > 0 {
				engine.FailUpload = 3
			}
			adaptertest.Append(t, path, c.records...)
			if err := engine.Sync(); !errors.Is(err, adaptertest.ErrUpload) {
				t.Fatalf("sync = %v", err)
			}
			adaptertest.Append(t, path, c.late...)
			engine.Rebind()
			engine.MustSync()

			if got := engine.Contents(); !slices.Equal(got, c.want) {
				t.Fatalf("uploaded %d turns, want %d\ngot  %.60q\nwant %.60q", len(got), len(c.want), got, c.want)
			}
			for i, turn := range engine.Turns {
				if turn.TurnSeq != i+1 {
					t.Fatalf("turn %d has turn_seq %d", i, turn.TurnSeq)
				}
				if model, ok := c.models[turn.ContentText]; ok && turn.Model != model {
					t.Errorf("%s model = %q, want %q", turn.ContentText, turn.Model, model)
				}
			}
			if slices.Max(engine.Batches) > 100 {
				t.Errorf("batches = %v", engine.Batches)
			}
		})
	}
}

// Rebuilding a deferred event reads its record again. These cases swap the
// process-wide reader, so they cannot run in parallel.
func TestDeferredEventRebuildFailures(t *testing.T) {
	transcript := slices.Concat(
		[]string{meta, turnContext("t1", "gpt-x")},
		adaptertest.Repeat(noise, adaptertest.PageLines-3),
		[]string{event("assistant", "older")},
		[]string{turnContext("t2", "gpt-x"), canonical("assistant", "newer", "newer")},
	)
	read := collector.ReadRecordAtFn
	t.Cleanup(func() { collector.ReadRecordAtFn = read })

	t.Run("transient read error holds progress and order", func(t *testing.T) {
		for _, records := range [][]string{transcript, transcript[:adaptertest.PageLines]} {
			reader := adaptertest.Open(t, codex.Collector(), "c1", records...)
			if len(records) == adaptertest.PageLines {
				// The end-of-file flush needs a page that leaves the event queued.
				reader.Append(noise)
			}
			reader.Poll()
			held := reader.Cursor.CommittedOffset

			collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) { return nil, errors.New("transient EIO") }
			failed := reader.Poll()
			collector.ReadRecordAtFn = read
			if len(failed.Turns) != 0 || failed.Unsupported != 0 || failed.More || failed.NextOffset != held || len(failed.Deferred) != 1 {
				t.Fatalf("failed poll = turns:%v unsupported:%d more:%v offset:%d (held %d) queued:%d",
					failed.Turns, failed.Unsupported, failed.More, failed.NextOffset, held, len(failed.Deferred))
			}

			want := []string{"older"}
			if len(records) > adaptertest.PageLines {
				want = []string{"older", "newer"}
			}
			if got := adaptertest.Contents(reader.Poll().Turns); !slices.Equal(got, want) {
				t.Fatalf("recovered poll = %q, want %q", got, want)
			}
		}
	})

	t.Run("changed record is dropped and counted", func(t *testing.T) {
		reader := adaptertest.Open(t, codex.Collector(), "c1", transcript...)
		reader.Poll()
		collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) { return []byte(event("assistant", "tampered")), nil }
		delta := reader.Poll()
		collector.ReadRecordAtFn = read
		if got := adaptertest.Contents(delta.Turns); !slices.Equal(got, []string{"newer"}) || delta.Unsupported != 1 {
			t.Fatalf("turns = %q, unsupported = %d", got, delta.Unsupported)
		}
	})
}
