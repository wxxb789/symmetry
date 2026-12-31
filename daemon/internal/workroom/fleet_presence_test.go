package workroom

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
)

func TestFleetClientJoinsTheTeamTopicWithTheInstanceToken(t *testing.T) {
	t.Parallel()
	socket := phxtest.New(t, "fleet:team-1")
	var dialed string
	var protocols []string
	dial := func(ctx context.Context, raw string, offered []string, headers http.Header) (phx.Socket, error) {
		dialed, protocols = raw, offered
		return socket.Dialer()(ctx, raw, offered, headers)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewFleetClient(baseURL, "instance-token", "team-1", dial).Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	join := socket.Next(t, "phx_join")

	if join.Topic != "fleet:team-1" || !strings.HasPrefix(dialed, "wss://control.example/socket/websocket?") {
		t.Fatalf("joined %s over %s", join.Topic, dialed)
	}
	if want := []string{"phoenix", phx.AuthSubprotocol("instance-token")}; !slices.Equal(protocols, want) {
		t.Fatalf("protocols = %q, want %q", protocols, want)
	}
}
