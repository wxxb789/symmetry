package phx_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

func TestBackoffNormalizesItsBounds(t *testing.T) {
	t.Parallel()
	const second = time.Second
	for name, test := range map[string]struct{ in, want phx.Backoff }{
		"zero":            {phx.Backoff{}, phx.Backoff{Min: second, Max: 8 * second, HealthyAfter: 10 * second}},
		"negative":        {phx.Backoff{Min: -1, Max: -1, HealthyAfter: -1}, phx.Backoff{Min: second, Max: 8 * second, HealthyAfter: 10 * second}},
		"inverted":        {phx.Backoff{Min: 4 * second, Max: 2 * second, HealthyAfter: second}, phx.Backoff{Min: 4 * second, Max: 8 * second, HealthyAfter: second}},
		"above defaults":  {phx.Backoff{Min: 20 * second, HealthyAfter: second}, phx.Backoff{Min: 20 * second, Max: 20 * second, HealthyAfter: second}},
		"already bounded": {phx.Backoff{Min: 2 * second, Max: 3 * second, HealthyAfter: second}, phx.Backoff{Min: 2 * second, Max: 3 * second, HealthyAfter: second}},
	} {
		if got := test.in.Normalize(second, 8*second); got != test.want {
			t.Errorf("%s: Normalize = %+v, want %+v", name, got, test.want)
		}
	}
}

// Delays double up to Max and return to Min only after a session that stayed
// joined for HealthyAfter.
func TestRunBacksOffUntilAHealthySessionAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const second = time.Second
		policy := phx.Backoff{Min: second, Max: 8 * second, HealthyAfter: 10 * second}
		joinedFor := []time.Duration{0, 9 * second, 0, 0, 10 * second, 0}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var delays []time.Duration
		var last time.Time
		attempts := 0
		err := phx.Run(ctx, policy, func(context.Context) (time.Duration, error) {
			if attempts > 0 {
				delays = append(delays, time.Since(last))
			}
			if attempts == len(joinedFor) {
				cancel()
				return 0, nil
			}
			joined := joinedFor[attempts]
			attempts++
			last = time.Now()
			return joined, errors.New("disconnected")
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
		want := []time.Duration{2 * second, 4 * second, 8 * second, 8 * second, second, 2 * second}
		if !slices.Equal(delays, want) {
			t.Fatalf("delays = %v, want %v", delays, want)
		}
	})
}
