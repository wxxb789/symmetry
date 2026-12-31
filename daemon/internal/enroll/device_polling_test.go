package enroll_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/enroll"
)

var start = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// reply scripts one token-endpoint answer. The zero value approves the grant.
type reply struct {
	status     int
	oauthError string
	retryAfter string
	network    bool
	latency    time.Duration
}

var (
	pending  = reply{status: 400, oauthError: "authorization_pending"}
	slowDown = reply{status: 400, oauthError: "slow_down"}
	timeout  = reply{network: true}
)

func (r reply) after(retryAfter string) reply {
	r.retryAfter = retryAfter
	return r
}

// poll runs PollAccessToken on a fake clock and returns the waits it made and
// the number of token requests. The last reply is an approval.
func poll(t *testing.T, interval, expiresIn int, replies ...reply) (token string, waits []time.Duration, requests int, err error) {
	t.Helper()
	now := start
	client := &enroll.DeviceClient{
		AuthorityURL: "https://login.example.com",
		Now:          func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			now = now.Add(d)
			return nil
		},
		HTTP: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			var next reply
			if requests < len(replies) {
				next = replies[requests]
			}
			requests++
			now = now.Add(next.latency)
			if next.network {
				return nil, errors.New("connection timeout")
			}
			if next.status == 0 {
				return jsonResponse(http.StatusOK, `{"access_token":"delegated"}`), nil
			}
			response := jsonResponse(next.status, `{"error":"`+next.oauthError+`"}`)
			response.Header.Set("retry-after", next.retryAfter)
			return response, nil
		})},
	}
	token, err = client.PollAccessToken(context.Background(), &enroll.DeviceCode{DeviceCode: "d", Interval: interval, ExpiresIn: expiresIn})
	return token, waits, requests, err
}

func seconds(values ...int) []time.Duration {
	durations := make([]time.Duration, len(values))
	for i, value := range values {
		durations[i] = time.Duration(value) * time.Second
	}
	return durations
}

func TestPollPacing(t *testing.T) {
	t.Parallel()
	// 55s after the first poll, which happens one 5s interval after start.
	httpDate := start.Add(60 * time.Second).Format(http.TimeFormat)
	cases := []struct {
		name     string
		interval int
		replies  []reply
		waits    []time.Duration
	}{
		{"advertised interval first", 7, []reply{pending}, seconds(7, 7)},
		{"default interval", 0, []reply{pending}, seconds(5, 5)},
		{"slow_down raises the floor for good", 2, []reply{slowDown, slowDown, pending}, seconds(2, 7, 12, 12)},
		{"slow_down with a longer Retry-After", 2, []reply{slowDown.after("17"), pending}, seconds(2, 17, 17)},
		{"Retry-After seconds applies once", 5, []reply{pending.after("55"), pending}, seconds(5, 55, 5)},
		{"Retry-After HTTP date", 5, []reply{pending.after(httpDate)}, seconds(5, 55)},
		{"Retry-After below the floor", 10, []reply{pending.after("1")}, seconds(10, 10)},
		{"network errors back off", 5, []reply{timeout, timeout, timeout}, seconds(5, 10, 20, 30)},
		{"server errors back off", 5, []reply{{status: 503}, {status: 429}}, seconds(5, 10, 20)},
		{"backoff never undercuts a long interval", 40, []reply{timeout}, seconds(40, 45)},
		{"backoff never accelerates after Retry-After", 5, []reply{pending.after("55"), timeout}, seconds(5, 55, 60)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token, waits, _, err := poll(t, tc.interval, 3600, tc.replies...)
			if err != nil || token != "delegated" || !slices.Equal(waits, tc.waits) {
				t.Fatalf("token %q waits %v err %v, want waits %v", token, waits, err, tc.waits)
			}
		})
	}
}

func TestPollGivesUp(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		expiresIn int
		replies   []reply
		requests  int
	}{
		{"expires before the first poll", 1, nil, 0},
		{"next wait would pass the deadline", 12, []reply{pending.after("60")}, 1},
		{"success decoded after the deadline", 8, []reply{{latency: 10 * time.Second}}, 1},
		{"authorization declined", 600, []reply{{status: 400, oauthError: "authorization_declined"}}, 1},
		{"device code expired", 600, []reply{{status: 400, oauthError: "expired_token"}}, 1},
		{"unknown client error", 600, []reply{{status: 400, oauthError: "invalid_client"}}, 1},
		{"a fourth transient error", 600, []reply{timeout, timeout, timeout, timeout}, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token, _, requests, err := poll(t, 5, tc.expiresIn, tc.replies...)
			if err == nil || token != "" || requests != tc.requests {
				t.Fatalf("token %q requests %d err %v, want an error after %d requests", token, requests, err, tc.requests)
			}
		})
	}
}
