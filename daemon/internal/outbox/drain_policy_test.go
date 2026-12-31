package outbox_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func unavailable() controltest.Reply { return controltest.Error(503, "enrollment_rate_limited") }

// SkipOnFailure (the serve tick): an unresolved row holds back only its lane.
func TestSkipOnFailureHoldsOnlyTheLaneOfAnUnresolvedRow(t *testing.T) {
	t.Parallel()
	type receipt struct{ kind, name string }
	cases := []struct {
		name string
		rows []receipt
		// failing is the index of the row Control cannot take on the first tick.
		failing int
		held    []string
	}{
		{
			name: "publish holds later turn rows and terminals only",
			rows: []receipt{{terminal, "transition-early"}, {publish, "turn-1"}, {effect, "action-key-1"},
				{stopProof, "switch-a"}, {resumed, "switch-b"}, {turnStart, "turn-2"}, {terminal, "transition-late"}},
			failing: 1, held: []string{"turn-1", "turn-2", "transition-late"},
		},
		{
			name: "terminal holds nothing",
			rows: []receipt{{terminal, "transition-1"}, {turnStart, "turn-1"}, {terminal, "transition-2"}},
			held: []string{"transition-1"},
		},
		{
			// Both receipts of one switch share its id, hence the shared name.
			name: "stop proof holds only its own switch",
			rows: []receipt{{stopProof, "switch-a"}, {completion, "switch-a"}, {completion, "switch-b"}, {terminal, "transition-1"}},
			held: []string{"switch-a", "switch-a"},
		},
		{
			name: "switch completion holds only its own switch",
			rows: []receipt{{completion, "switch-a"}, {resumed, "switch-a"}, {stopProof, "switch-b"}},
			held: []string{"switch-a", "switch-a"},
		},
		{
			name: "effects hold nothing",
			rows: []receipt{{effect, "action-key-1"}, {effect, "action-key-2"}, {terminal, "transition-1"}},
			held: []string{"action-key-1"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var messages []outbox.Message
			var paths, held []string
			for i, row := range tc.rows {
				var replies []controltest.Reply
				if i == tc.failing {
					replies = []controltest.Reply{unavailable()}
				}
				messages = append(messages, f.add(row.kind, row.name, replies...))
				paths = append(paths, f.paths[row.name])
			}
			f.journal(messages...)
			rows := f.pending()

			report, err := f.drain(outbox.SkipOnFailure)
			if err == nil || report.Pending != len(tc.held) || report.Acknowledged != len(tc.rows)-len(tc.held) {
				t.Fatalf("first tick = %+v, %v", report, err)
			}
			for _, row := range f.pending() {
				i := slices.IndexFunc(rows, func(r state.OutboxItem) bool { return r.ID == row.ID })
				held = append(held, tc.rows[i].name)
			}
			if !slices.Equal(held, tc.held) {
				t.Fatalf("held = %v, want %v", held, tc.held)
			}
			before := len(f.requested())
			if report, err := f.drain(outbox.SkipOnFailure); err != nil || report.Acknowledged != len(tc.held) {
				t.Fatalf("second tick = %+v, %v", report, err)
			}
			if got := len(f.requested()) - before; got != len(tc.held) {
				t.Fatalf("second tick sent %d rows", got)
			}
		})
	}
}

// HaltOnFailure (recover) stops at the first unresolved row, keeping what it
// already learned about held rows.
func TestHaltOnFailureStopsAtTheFirstUnresolvedRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.journal(
		f.add(terminal, "transition-held", controltest.Error(409, "terminal_grace_expired")),
		f.add(effect, "action-unavailable", unavailable()),
		f.add(effect, "action-later"),
	)
	report, err := f.drain(outbox.HaltOnFailure)
	if report != (outbox.Report{Pending: 3, Deferred: 1}) || err == nil ||
		!strings.Contains(err.Error(), "transition-held") || !strings.Contains(err.Error(), "action-unavailable") {
		t.Fatalf("Drain = %+v, %v", report, err)
	}
	if len(f.sent("action-later")) != 0 {
		t.Fatal("a row after the failure was sent")
	}
}

// A terminal past its grace window stays as evidence: tried once per pass,
// never acknowledged, and it blocks nothing under either policy.
func TestGraceExpiredTerminalIsHeldWithoutBlocking(t *testing.T) {
	t.Parallel()
	for name, policy := range map[string]outbox.Policy{"halt": outbox.HaltOnFailure, "skip": outbox.SkipOnFailure} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			expired := controltest.Error(409, "terminal_grace_expired")
			f.journal(f.add(terminal, "transition-1", expired, expired), f.add(terminal, "transition-2"))

			report, err := f.drain(policy)
			if report != (outbox.Report{Acknowledged: 1, Pending: 1, Deferred: 1}) || err == nil ||
				!strings.Contains(err.Error(), "unresolved") || len(f.sent("transition-1")) != 1 {
				t.Fatalf("Drain = %+v, %v", report, err)
			}
		})
	}
}

func TestTurnRefusalsRetireOnlyBodiesThatCanNeverBeAccepted(t *testing.T) {
	t.Parallel()
	const retired, held, unresolved = "retired", "held", "unresolved"
	cases := []struct {
		kind   string
		status int
		code   string
		want   string
	}{
		{turnStart, 409, "run_not_active", retired},
		{turnStart, 409, "turn_closed", retired},
		{turnStart, 409, "idempotency_conflict", retired},
		{publish, 409, "turn_closed", retired},
		{publish, 409, "idempotency_conflict", retired},
		{publish, 409, "run_not_active", held},
		{publish, 409, "turn_not_active", held},
		{hold, 409, "run_not_active", held},
		{publish, 409, "stale_room_seq", held},
		{turnStart, 401, "unauthorized", unresolved},
		{turnStart, 429, "enrollment_rate_limited", unresolved},
		{publish, 503, "enrollment_rate_limited", unresolved},
	}
	for _, tc := range cases {
		t.Run(tc.kind+" "+tc.code, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			refusal := controltest.Reply{Status: tc.status, Body: []byte(`{"error":"` + tc.code + `","retry":"after_refresh","detail":"scripted"}`)}
			// The effect row behind it is in no lane: only a halt stops it.
			f.journal(f.add(tc.kind, "turn-1", refusal), f.add(effect, "action-later"))

			report, err := f.drain(outbox.HaltOnFailure)
			want := map[string]outbox.Report{
				retired:    {Acknowledged: 2},
				held:       {Acknowledged: 1, Pending: 1, Deferred: 1},
				unresolved: {Pending: 2},
			}[tc.want]
			if report != want || (err == nil) != (tc.want == retired) {
				t.Fatalf("Drain = %+v, %v; want %s", report, err, tc.want)
			}
		})
	}
}

func TestUnknownKindIsDeferredWithoutBlockingLaterRows(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.exec(`INSERT INTO outbox (id, kind, payload, created_at) VALUES ('old', 'telemetry:x', '{}', '2026-01-01T00:00:00Z')`)
	f.journal(f.add(terminal, "transition-1"))

	report, err := f.drain(outbox.HaltOnFailure)
	if report != (outbox.Report{Acknowledged: 1, Pending: 1, Deferred: 1}) || err == nil || !strings.Contains(err.Error(), "telemetry:x") {
		t.Fatalf("Drain = %+v, %v", report, err)
	}
}

func TestOnlyACompletedHaltingDrainCheckpointsTheWAL(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		policy  outbox.Policy
		replies []controltest.Reply
		busy    bool
	}{
		"complete halting walk": {policy: outbox.HaltOnFailure, busy: true},
		"halted walk":           {policy: outbox.HaltOnFailure, replies: []controltest.Reply{unavailable()}},
		"skipping walk":         {policy: outbox.SkipOnFailure},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.journal(f.add(terminal, "transition-1", tc.replies...))
			// A reader pinning an old snapshot keeps the WAL from draining.
			_, read := f.store.Pools()
			reader, err := read.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Rollback() }()
			var count int
			if err := reader.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			f.journal(f.add(effect, "action-key-1"))

			report, err := f.drain(tc.policy)
			if report.CheckpointBusy != tc.busy || (err != nil) != (tc.busy || tc.replies != nil) {
				t.Fatalf("Drain = %+v, %v", report, err)
			}
		})
	}
}

// A failed bookkeeping write leaves the row pending; the next drain converges
// without settling the bound Run twice.
func TestFailedOutboxWritesLeaveTheRowForTheNextDrain(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		column  string
		replies []controltest.Reply
		want    []string
	}{
		"delivery attempt": {column: "attempts", replies: []controltest.Reply{unavailable()},
			want: []string{"record delivery attempt", "503"}},
		"acknowledgement": {column: "acked_at", want: []string{"ack gdd-effect:", "write refused"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			settledID := outbox.EffectTerminalID("action-key-1", runID, "succeeded")
			f.add(terminal, settledID)
			f.journal(f.add(effect, "action-key-1", tc.replies...).Settling(runID, claimID))
			f.exec(`CREATE TRIGGER refuse BEFORE UPDATE OF ` + tc.column + ` ON outbox
				WHEN old.id LIKE 'gdd-effect:%' BEGIN SELECT RAISE(ABORT, 'write refused'); END`)

			_, err := f.drain(outbox.HaltOnFailure)
			for _, part := range tc.want {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Fatalf("Drain = %v, want %q", err, part)
				}
			}
			if rows := f.pending(); len(rows) == 0 || !strings.HasPrefix(rows[0].Kind, effect) {
				t.Fatalf("rows = %v", rows)
			}
			f.exec(`DROP TRIGGER refuse`)
			if report, err := f.drain(outbox.HaltOnFailure); err != nil || report.Pending != 0 {
				t.Fatalf("second drain = %+v, %v", report, err)
			}
			if got := len(f.sent(settledID)); got != 1 {
				t.Fatalf("terminal deliveries = %d", got)
			}
		})
	}
}
