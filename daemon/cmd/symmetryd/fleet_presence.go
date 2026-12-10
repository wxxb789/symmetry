package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/workroom"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// fleetPresenceDialer is overridable in tests so symmetryd's live Fleet Presence
// producer can be verified end-to-end without real sockets.
var fleetPresenceDialer workroom.Dialer = func(ctx context.Context, rawURL string, protocols []string, headers http.Header) (workroom.Socket, error) {
	return ws.Dial(ctx, rawURL, protocols, headers)
}

// newFleetPresenceSupervisor starts a single persistent `fleet:<team_id>` Phoenix
// Presence client for this enrolled instance once Control reports `team_id` (P2-05).
func newFleetPresenceSupervisor(parentCtx context.Context, runtime *daemonRuntime) (stop func(), ensure func(teamID string)) {
	presenceCtx, cancel := context.WithCancel(parentCtx)
	startedTeam := ""
	var done chan struct{}

	ensure = func(teamID string) {
		teamID = strings.TrimSpace(teamID)
		if teamID == "" || teamID == startedTeam || !strings.HasPrefix(runtime.token, "sym_inst_") {
			return
		}
		startedTeam = teamID
		client := workroom.NewFleetClient(runtime.enrollment.ControlURL, runtime.token, teamID, fleetPresenceDialer)
		done = make(chan struct{})
		go func() {
			defer close(done)
			_ = client.Run(presenceCtx)
		}()
	}

	stop = func() {
		cancel()
		if done != nil {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	}
	return stop, ensure
}
