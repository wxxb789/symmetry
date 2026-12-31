package workroom

import (
	"context"
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestCommandReferencingATombstoneIsNotProcessed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		command map[string]any
		n       int64
	}{
		{"covers a tombstoned sequence", steerCommand(71, 12, "secret"), 71},
		{"payload names a tombstoned event", steerCommand(72, 13, "see "+eventUUID(12)), 72},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probe := newProbe(t)
			tombstones := []state.QuarantineTombstone{{EventSeq: 12, RedactedEventID: eventUUID(12)}}
			if err := probe.store.SaveWorkroomCursorWithTombstones(context.Background(), roomID, 12, 1, tombstones); err != nil {
				t.Fatal(err)
			}

			if err := probe.apply(tc.command); err != nil {
				t.Fatal(err)
			}

			probe.assertUntouched(t, tc.n)
		})
	}
}

var errLookup = errors.New("tombstone lookup failed")

type brokenSequenceLookup struct{ *state.Store }

func (brokenSequenceLookup) IsSequenceOrEventQuarantined(context.Context, string, int64, string) (bool, error) {
	return false, errLookup
}

type brokenEventLookup struct{ *state.Store }

func (brokenEventLookup) ListQuarantinedEventIDs(context.Context, string) ([]string, error) {
	return nil, errLookup
}

func TestTombstoneLookupFailureFailsClosed(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(*state.Store) Store{
		"sequence lookup": func(s *state.Store) Store { return brokenSequenceLookup{s} },
		"event lookup":    func(s *state.Store) Store { return brokenEventLookup{s} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := statetest.Open(t)
			probe := probeOn(store, broken(store))

			if err := probe.apply(steerCommand(73, 3, "go")); !errors.Is(err, errLookup) {
				t.Fatalf("err = %v", err)
			}

			probe.assertUntouched(t, 73)
		})
	}
}
