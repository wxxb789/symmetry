package workroom

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// FleetClient maintains a persistent Phoenix Channel join on `fleet:<team_id>`
// authenticated with the enrolled instance credential so Control's Phoenix
// Presence tracker observes live daemon connectivity.
type FleetClient struct {
	BaseURL           string
	Token             string
	TeamID            string
	Dial              Dialer
	Heartbeat         time.Duration
	MinBackoff        time.Duration
	MaxBackoff        time.Duration
	ReadTimeout       time.Duration
	HealthyResetAfter time.Duration

	joinReadyOnce sync.Once
	joinReadyCh   chan struct{}
}

// NewFleetClient constructs a Phoenix Presence client for `fleet:<teamID>`.
func NewFleetClient(baseURL, token, teamID string, dial Dialer) *FleetClient {
	return &FleetClient{
		BaseURL:           baseURL,
		Token:             token,
		TeamID:            teamID,
		Dial:              dial,
		Heartbeat:         25 * time.Second,
		MinBackoff:        500 * time.Millisecond,
		MaxBackoff:        15 * time.Second,
		ReadTimeout:       75 * time.Second,
		HealthyResetAfter: 10 * time.Second,
		joinReadyCh:       make(chan struct{}),
	}
}

// WaitInitialJoin blocks until the initial `fleet:<team_id>` join succeeds or ctx expires.
func (f *FleetClient) WaitInitialJoin(ctx context.Context) error {
	if f.joinReadyCh == nil {
		return nil
	}
	select {
	case <-f.joinReadyCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FleetClient) markJoined() {
	if f.joinReadyCh == nil {
		return
	}
	f.joinReadyOnce.Do(func() {
		close(f.joinReadyCh)
	})
}

// Run keeps `fleet:<team_id>` joined with exponential backoff until ctx is canceled.
func (f *FleetClient) Run(ctx context.Context) error {
	if strings.TrimSpace(f.TeamID) == "" {
		return errors.New("fleet presence client requires team_id")
	}
	if f.Dial == nil {
		return errors.New("fleet presence client requires a websocket dialer")
	}
	policy := phx.Backoff{Min: f.MinBackoff, Max: f.MaxBackoff, HealthyAfter: f.HealthyResetAfter}.
		Normalize(500*time.Millisecond, 15*time.Second)
	return phx.Run(ctx, policy, f.session)
}

func (f *FleetClient) session(ctx context.Context) (time.Duration, error) {
	session, err := phx.Dial(ctx, phx.Options{
		BaseURL:     f.BaseURL,
		Token:       f.Token,
		Dial:        f.Dial,
		Heartbeat:   f.Heartbeat,
		ReadTimeout: f.ReadTimeout,
	})
	if err != nil {
		return 0, err
	}
	defer session.Close()

	channel, err := session.Join(ctx, "fleet:"+f.TeamID, map[string]any{
		"protocol_version": gen.ProtocolVersion,
	})
	if err != nil {
		return 0, err
	}
	f.markJoined()
	joinedAt := time.Now()

	for {
		select {
		case <-ctx.Done():
			return time.Since(joinedAt), ctx.Err()
		case <-session.Done():
			if ctx.Err() != nil {
				return time.Since(joinedAt), ctx.Err()
			}
			return time.Since(joinedAt), session.Err()
		case <-channel.Frames():
		}
	}
}
