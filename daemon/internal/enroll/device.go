// Package enroll implements the Entra device authorization grant and the
// daemon's one-time instance enrollment.
package enroll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

const maxDeviceResponseBytes = 256 << 10

// DeviceCode is the Entra device authorization response.
type DeviceCode struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresIn               int
	Interval                int
}

// TokenSource requests device codes and polls for delegated access tokens.
type TokenSource interface {
	RequestDeviceCode(ctx context.Context) (*DeviceCode, error)
	PollAccessToken(ctx context.Context, code *DeviceCode) (string, error)
}

// DeviceClient talks to a fixed Entra v2 authority.
type DeviceClient struct {
	HTTP         *http.Client
	AuthorityURL string
	ClientID     string
	Scope        string

	// Now and Sleep are injectable for deterministic pacing tests.
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
}

// RequestDeviceCode starts the device authorization grant.
func (d *DeviceClient) RequestDeviceCode(ctx context.Context) (*DeviceCode, error) {
	form := url.Values{
		"client_id": {d.ClientID},
		"scope":     {d.Scope},
	}

	var payload struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}

	if err := d.postForm(ctx, "/oauth2/v2.0/devicecode", form, &payload); err != nil {
		return nil, err
	}

	return &DeviceCode{
		DeviceCode:              payload.DeviceCode,
		UserCode:                payload.UserCode,
		VerificationURI:         payload.VerificationURI,
		VerificationURIComplete: payload.VerificationURIComplete,
		ExpiresIn:               payload.ExpiresIn,
		Interval:                payload.Interval,
	}, nil
}

// PollAccessToken waits for the delegated user to complete the device grant.
func (d *DeviceClient) PollAccessToken(ctx context.Context, code *DeviceCode) (string, error) {
	lifetime := time.Duration(code.ExpiresIn) * time.Second
	if code.ExpiresIn <= 0 {
		lifetime = 15 * time.Minute
	}

	deadline := d.now().Add(lifetime)
	ctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()

	// floorDelay tracks the RFC 8628 advertised / slow_down pacing floor independently of
	// transient exponential backoff so a transient failure cap can never undercut it.
	floorDelay := time.Duration(code.Interval) * time.Second
	if floorDelay <= 0 {
		floorDelay = 5 * time.Second
	}

	// RFC 8628 requires waiting the advertised interval before the first poll.
	if err := d.sleep(ctx, floorDelay); err != nil {
		return "", err
	}

	transientAttempts := 0
	effectiveDelay := floorDelay

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !d.now().Before(deadline) {
			return "", errors.New("device authorization expired before approval")
		}

		accessToken, retryAfter, outcome, err := d.pollOnce(ctx, code.DeviceCode)
		var nextDelay time.Duration
		switch outcome {
		case pollToken:
			// Recheck deadline/cancellation after decoding so a late response never wins over expiry.
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if !d.now().Before(deadline) {
				return "", errors.New("device authorization expired before approval")
			}
			return accessToken, nil

		case pollFatal:
			return "", err

		case pollPending:
			transientAttempts = 0
			nextDelay = floorDelay
			if retryAfter > nextDelay {
				nextDelay = retryAfter
			}
			effectiveDelay = nextDelay

		case pollSlowDown:
			transientAttempts = 0
			floorDelay += 5 * time.Second
			if retryAfter > floorDelay {
				floorDelay = retryAfter
			}
			nextDelay = floorDelay
			effectiveDelay = nextDelay

		case pollTransient:
			transientAttempts++
			if transientAttempts > 3 {
				return "", fmt.Errorf("entra device poll failed: %w", err)
			}
			nextDelay = transientDelay(effectiveDelay, floorDelay, retryAfter)
			effectiveDelay = nextDelay
		}

		remaining := deadline.Sub(d.now())
		if remaining <= 0 {
			return "", errors.New("device authorization expired before approval")
		}
		if nextDelay > remaining {
			return "", errors.New("device authorization expired before approval")
		}
		if err := d.sleep(ctx, nextDelay); err != nil {
			return "", err
		}
	}
}

type pollOutcome int

const (
	pollToken pollOutcome = iota
	pollPending
	pollSlowDown
	pollTransient
	pollFatal
)

// transientDelay derives the next transient wait from the current effective interval so
// connection timeouts slow down immediately (e.g. 5s -> 10s -> 20s -> 30s) and NEVER
// accelerate below the current effective interval (e.g. after Retry-After: 55s on a 5s floor).
func transientDelay(effective, floor, retryAfter time.Duration) time.Duration {
	base := effective
	if floor > base {
		base = floor
	}
	backoff := base * 2
	if backoff < 500*time.Millisecond {
		backoff = 500 * time.Millisecond
	}
	capDelay := 30 * time.Second
	if base >= capDelay {
		// Never clamp below the current effective interval; strictly increase on timeout.
		capDelay = base + 5*time.Second
	}
	if backoff > capDelay {
		backoff = capDelay
	}
	if backoff <= base {
		backoff = base + 5*time.Second
	}
	if retryAfter > backoff {
		backoff = retryAfter
	}
	return backoff
}

func (d *DeviceClient) pollOnce(ctx context.Context, deviceCode string) (string, time.Duration, pollOutcome, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {d.ClientID},
		"device_code": {deviceCode},
	}

	response, err := d.sendForm(ctx, "/oauth2/v2.0/token", form)
	if err != nil {
		return "", 0, pollTransient, fmt.Errorf("entra device poll: %w", err)
	}
	defer response.Body.Close()

	limited := io.LimitReader(response.Body, maxDeviceResponseBytes)
	retryAfter := retryAfterDelay(response.Header.Get("retry-after"), d.now())

	if response.StatusCode == http.StatusOK {
		var payload struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(limited).Decode(&payload); err != nil {
			return "", 0, pollTransient, err
		}
		if payload.AccessToken == "" {
			return "", 0, pollTransient, errors.New("entra token response had no access token")
		}
		return payload.AccessToken, 0, pollToken, nil
	}

	var payload struct {
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
	}
	_ = json.NewDecoder(limited).Decode(&payload)

	switch payload.Error {
	case "authorization_pending":
		return "", retryAfter, pollPending, errors.New("authorization pending")
	case "slow_down":
		return "", retryAfter, pollSlowDown, errors.New("device poll slowed down")
	case "authorization_declined":
		return "", 0, pollFatal, errors.New("device authorization was declined")
	case "expired_token":
		return "", 0, pollFatal, errors.New("device authorization expired")
	default:
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			return "", retryAfter, pollTransient, fmt.Errorf("entra device token error: %s", payload.Error)
		}
		return "", 0, pollFatal, fmt.Errorf("entra device token error: %s", payload.Error)
	}
}

func retryAfterDelay(value string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(trimmed); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if parsed, err := http.ParseTime(trimmed); err == nil {
		delta := parsed.Sub(now)
		if delta > 0 {
			return delta
		}
	}
	return 0
}

func (d *DeviceClient) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *DeviceClient) sleep(ctx context.Context, duration time.Duration) error {
	if d.Sleep != nil {
		return d.Sleep(ctx, duration)
	}

	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (d *DeviceClient) postForm(ctx context.Context, path string, form url.Values, target any) error {
	response, err := d.sendForm(ctx, path, form)
	if err != nil {
		return fmt.Errorf("entra device request: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("entra device request failed with status %d", response.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(response.Body, maxDeviceResponseBytes)).Decode(target)
}

func (d *DeviceClient) sendForm(ctx context.Context, path string, form url.Values) (*http.Response, error) {
	endpoint, err := d.resolve(path)
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("content-type", "application/x-www-form-urlencoded")
	request.Header.Set("accept", "application/json")
	return d.http().Do(request)
}

func (d *DeviceClient) resolve(path string) (string, error) {
	authority := strings.TrimSuffix(strings.TrimRight(d.AuthorityURL, "/"), "/v2.0")
	parsed, err := url.Parse(authority + path)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("entra authority must use http or https")
	}
	if parsed.Scheme != "https" && !isLoopbackHost(parsed.Hostname()) {
		return "", errors.New("entra authority must use https outside loopback development")
	}
	return parsed.String(), nil
}

var defaultHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (d *DeviceClient) http() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return defaultHTTPClient
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Flow is the observable interactive enrollment sequence.
type Flow struct {
	Device TokenSource
	Enroll func(ctx context.Context, accessToken string) (*control.EnrollResult, error)
	Save   func(ctx context.Context, result *control.EnrollResult) error
	Out    io.Writer
}

// Run prints the user code, redeems the delegated access token, and persists
// the issued instance credential.
func (f *Flow) Run(ctx context.Context) error {
	out := f.Out
	if out == nil {
		out = os.Stdout
	}

	code, err := f.Device.RequestDeviceCode(ctx)
	if err != nil {
		return err
	}

	verification := code.VerificationURIComplete
	if verification == "" {
		verification = code.VerificationURI
	}
	if _, err := fmt.Fprintf(out, "Open %s and enter code %s\n", verification, code.UserCode); err != nil {
		return err
	}

	accessToken, err := f.Device.PollAccessToken(ctx, code)
	if err != nil {
		return err
	}

	result, err := f.Enroll(ctx, accessToken)
	if err != nil {
		return err
	}
	if err := f.Save(ctx, result); err != nil {
		return err
	}

	_, err = fmt.Fprintf(out, "Enrolled instance %s; token expires %s\n", result.InstanceID, result.TokenExpiresAt.UTC().Format(time.RFC3339))
	return err
}
