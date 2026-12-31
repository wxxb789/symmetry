package control_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestSteerReceiptsReplayUnderTheInstanceToken(t *testing.T) {
	t.Parallel()
	fake := controltest.New(t)
	base := "/api/v2/runs/" + runID + "/steer/" + commandID
	applied := func(replayed bool) controltest.Reply {
		return controltest.JSON(200, map[string]any{"replayed": replayed, "command_id": commandID, "seq": 3, "outcome": "applied"})
	}
	unapplied := func(replayed bool) controltest.Reply {
		return controltest.JSON(200, map[string]any{"replayed": replayed, "outcome": "unknown", "disposition": "steer_unknown", "command_state": "unknown"})
	}
	fake.Handle(http.MethodPut, base+"/applied", "steer-applied-request", controltest.Script(applied(false), applied(true)))
	fake.Handle(http.MethodPut, base+"/unapplied", "steer-unapplied-request", controltest.Script(unapplied(false), unapplied(true)))
	client, err := control.New(fake.URL())
	must(t, err)

	for _, replayed := range []bool{false, true} {
		got, err := client.AckSteerApplied(ctx, instanceToken, runID, commandID,
			control.SteerAppliedRequest{ClaimID: claimID, TurnID: "turn-1", CoveredRoomSeq: 7})
		must(t, err)
		if got.Replayed != replayed || got.Outcome != "applied" {
			t.Errorf("applied = %+v", got)
		}
		refused, err := client.SteerUnapplied(ctx, instanceToken, runID, commandID,
			control.SteerUnappliedRequest{ClaimID: claimID, TurnID: "turn-1", Status: "unknown"})
		must(t, err)
		if refused.Replayed != replayed || refused.Outcome != "unknown" || refused.Disposition != "steer_unknown" {
			t.Errorf("unapplied = %+v", refused)
		}
	}

	var body map[string]any
	sent := fake.Requests()[0]
	must(t, json.Unmarshal(sent.Body, &body))
	want := map[string]any{"claim_id": claimID, "turn_id": "turn-1", "covered_room_seq": float64(7)}
	if !reflect.DeepEqual(body, want) || sent.Header.Get("authorization") != "Bearer "+instanceToken {
		t.Errorf("sent %v with %q", body, sent.Header.Get("authorization"))
	}
}
