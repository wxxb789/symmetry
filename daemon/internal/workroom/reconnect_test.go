package workroom

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
)

// Only time spent joined counts towards a healthy session: a join that fails,
// however slowly, and a short join both keep the backoff growing.
func TestReconnectBackoffResetsOnlyAfterAHealthyJoin(t *testing.T) {
	t.Parallel()
	type attempt struct {
		joinDelay time.Duration
		joinErr   error
		joinedFor time.Duration
	}
	rejected := errors.New("join write failed")
	attempts := []attempt{
		{joinDelay: time.Minute, joinErr: rejected},
		{joinedFor: time.Second},
		{joinedFor: 10 * time.Second},
		{joinErr: rejected},
	}
	wantDelays := []time.Duration{2 * time.Second, 4 * time.Second, time.Second, 2 * time.Second}

	for name, client := range map[string]struct {
		topic string
		run   func(phx.Dialer) func(context.Context) error
	}{
		"workroom": {topic, func(dial phx.Dialer) func(context.Context) error {
			c := NewClient(baseURL, "token", roomID, nil, dial)
			c.MinBackoff, c.MaxBackoff, c.HealthyResetAfter = time.Second, time.Minute, 10*time.Second
			c.Heartbeat = time.Hour
			return c.Run
		}},
		"fleet": {"fleet:team", func(dial phx.Dialer) func(context.Context) error {
			f := NewFleetClient(baseURL, "token", "team", dial)
			f.MinBackoff, f.MaxBackoff, f.HealthyResetAfter = time.Second, time.Minute, 10*time.Second
			f.Heartbeat = time.Hour
			return f.Run
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var delays []time.Duration
				var ended time.Time
				dials := 0
				dial := func(context.Context, string, []string, http.Header) (phx.Socket, error) {
					if dials > 0 {
						delays = append(delays, time.Since(ended))
					}
					if dials == len(attempts) {
						cancel()
						return nil, context.Canceled
					}
					next := attempts[dials]
					dials++
					socket := phxtest.New(t, client.topic)
					socket.OnWrite = func(frame phx.Frame) error {
						if frame.Event != "phx_join" {
							return nil
						}
						time.Sleep(next.joinDelay) // virtual time
						if next.joinErr != nil {
							ended = time.Now()
							return next.joinErr
						}
						time.AfterFunc(next.joinedFor, func() {
							ended = time.Now()
							_ = socket.Close()
						})
						return nil
					}
					return socket, nil
				}

				if err := client.run(dial)(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("Run = %v", err)
				}
				if !slices.Equal(delays, wantDelays) {
					t.Fatalf("delays = %v, want %v", delays, wantDelays)
				}
			})
		})
	}
}
