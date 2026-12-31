package outbox_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const secret = "hunter2-credential-value"

// boundary is the production egress envelope with one registered credential.
func boundary(t *testing.T) func([]byte) ([]byte, error) {
	t.Helper()
	b := egress.New(scrubber.NewRegistry())
	if err := b.Register([]string{secret}); err != nil {
		t.Fatal(err)
	}
	return func(raw []byte) ([]byte, error) {
		scrubbed, _, err := b.Envelope(raw)
		return scrubbed, err
	}
}

// Every outbox kind, on the immediate send and on replay: only scrubbed bytes
// are persisted, and exactly those bytes cross the wire, also for the kinds the
// client scrubs a second time.
func TestJournaledScrubbedBytesAreTheBytesOnTheWire(t *testing.T) {
	t.Parallel()
	for _, replay := range []bool{false, true} {
		for _, kind := range allKinds {
			name := kind + "-send"
			if replay {
				name = kind + "-drain"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				scrub := boundary(t)
				f.client.SetScrubber(scrub)
				// The secret reaches the payload through the receipt name where
				// the schema has free text.
				f.store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
					return scrub(bytes.ReplaceAll(raw, []byte(`"reply"`), []byte(`"token `+secret+`"`)))
				})
				entry := f.journal(f.add(kind, "receipt-one"))[0]
				rows := f.pending()
				if len(rows) != 1 || bytes.Contains(rows[0].Payload, []byte(secret)) {
					t.Fatalf("persisted = %v", rows)
				}
				var err error
				if replay {
					_, err = f.drain(outbox.HaltOnFailure)
				} else {
					_, err = f.box.Send(context.Background(), entry)
				}
				if err != nil {
					t.Fatal(err)
				}
				sent := f.sent("receipt-one")
				if len(sent) != 1 || !bytes.Equal(sent[0].Body, rows[0].Payload) {
					t.Fatalf("journaled %s\nsent %s", rows[0].Payload, sent[0].Body)
				}
			})
		}
	}
}

func TestJournalPersistsNothingItCannotScrubOrStore(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	cases := map[string]struct {
		prepare func(*testing.T, *fixture)
		message func(*fixture) outbox.Message
		want    error
	}{
		"no scrubber": {want: state.ErrOutboxScrubberRequired,
			prepare: func(_ *testing.T, f *fixture) { f.store.SetOutboxScrubber(nil) }},
		"unparseable payload": {
			prepare: func(t *testing.T, f *fixture) { f.store.SetOutboxScrubber(boundary(t)) },
			message: func(*fixture) outbox.Message {
				return outbox.Terminal(runID, "transition-1", []byte(`{"raw":"`+secret))
			}},
		"scrubber failure": {want: refused,
			prepare: func(_ *testing.T, f *fixture) {
				f.store.SetOutboxScrubber(func([]byte) ([]byte, error) { return nil, refused })
			}},
		"validator refusal": {want: refused,
			message: func(f *fixture) outbox.Message {
				return f.add(terminal, "transition-1").Validated(func([]byte) error { return refused })
			}},
		"store failure": {prepare: func(_ *testing.T, f *fixture) {
			f.exec(`CREATE TRIGGER full BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'store failure'); END`)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			var message outbox.Message
			if tc.message != nil {
				message = tc.message(f)
			} else {
				message = f.add(terminal, "transition-1")
			}
			entries, err := f.box.Journal(context.Background(), message)
			if err == nil || entries != nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Journal = %v, %v", entries, err)
			}
			if rows := f.pending(); len(rows) != 0 || len(f.requested()) != 0 {
				t.Fatalf("persisted = %v, sent = %v", rows, f.requested())
			}
		})
	}
}

func TestJournalWritesOneOrTwoMessagesAtomicallyInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("pair keeps argument order", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		if _, err := f.box.Journal(ctx, f.add(publish, "turn-b"), f.add(terminal, "transition-a")); err != nil {
			t.Fatal(err)
		}
		rows := f.pending()
		if len(rows) != 2 || !strings.HasPrefix(rows[0].Kind, publish) || !strings.HasPrefix(rows[1].Kind, terminal) {
			t.Fatalf("rows = %v", rows)
		}
	})

	cases := map[string]func(*fixture) []outbox.Message{
		"no message": func(*fixture) []outbox.Message { return nil },
		"three messages": func(f *fixture) []outbox.Message {
			return []outbox.Message{f.add(terminal, "transition-1"), f.add(terminal, "transition-2"), f.add(terminal, "transition-3")}
		},
		"pair superseding a row": func(f *fixture) []outbox.Message {
			return []outbox.Message{f.add(terminal, "transition-1"), f.add(hold, "turn-1")}
		},
		"pair binding a run": func(f *fixture) []outbox.Message {
			return []outbox.Message{f.add(effect, "action-key-1").Settling(runID, claimID), f.add(terminal, "transition-1")}
		},
		"one row conflicts": func(f *fixture) []outbox.Message {
			f.journal(outbox.Terminal(runID, "transition-1", []byte(`{"first":true}`)))
			return []outbox.Message{f.add(terminal, "transition-2"), f.add(terminal, "transition-1")}
		},
	}
	for name, messages := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			batch := messages(f)
			before := len(f.pending())
			if _, err := f.box.Journal(ctx, batch...); err == nil {
				t.Fatal("batch accepted")
			}
			if after := len(f.pending()); after != before {
				t.Fatalf("rows %d -> %d", before, after)
			}
		})
	}
}

func TestHoldReplacesThePublishOfItsTurnInOneTransaction(t *testing.T) {
	t.Parallel()
	for name, crash := range map[string]bool{"committed": false, "interrupted": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.journal(f.add(publish, "turn-1"), f.add(publish, "turn-2"))
			if crash {
				f.exec(`CREATE TRIGGER crash BEFORE UPDATE OF acked_at ON outbox BEGIN SELECT RAISE(ABORT, 'crash'); END`)
			}
			_, err := f.box.Journal(context.Background(), f.add(hold, "turn-1"))
			if (err != nil) != crash {
				t.Fatalf("Journal = %v", err)
			}
			var ids []string
			for _, row := range f.pending() {
				ids = append(ids, row.ID)
			}
			want := []string{publish + ":" + runID + ":turn-2", hold + ":" + runID + ":turn-1"}
			if crash {
				want = []string{publish + ":" + runID + ":turn-1", publish + ":" + runID + ":turn-2"}
			}
			if strings.Join(ids, " ") != strings.Join(want, " ") {
				t.Fatalf("pending = %v, want %v", ids, want)
			}
		})
	}
}
