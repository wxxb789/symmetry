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
	interval := time.Duration(code.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}

	deadline := time.Now().Add(time.Duration(code.ExpiresIn) * time.Second)
	if code.ExpiresIn <= 0 {
		deadline = time.Now().Add(15 * time.Minute)
	}

	for {
		if time.Now().After(deadline) {
			return "", errors.New("device authorization expired before approval")
		}

		accessToken, retryAfter, err := d.pollOnce(ctx, code.DeviceCode)
		if err == nil {
			return accessToken, nil
		}
		var pending *pollPending
		if !errors.As(err, &pending) {
			return "", err
		}
		if retryAfter > 0 {
			interval = retryAfter
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

type pollPending struct {
	reason string
}

func (p *pollPending) Error() string { return p.reason }

func (d *DeviceClient) pollOnce(ctx context.Context, deviceCode string) (string, time.Duration, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {d.ClientID},
		"device_code": {deviceCode},
	}

	response, err := d.sendForm(ctx, "/oauth2/v2.0/token", form)
	if err != nil {
		return "", 0, fmt.Errorf("entra device poll: %w", err)
	}
	defer response.Body.Close()

	limited := io.LimitReader(response.Body, maxDeviceResponseBytes)

	if response.StatusCode == http.StatusOK {
		var payload struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.NewDecoder(limited).Decode(&payload); err != nil {
			return "", 0, err
		}
		if payload.AccessToken == "" {
			return "", 0, errors.New("entra token response had no access token")
		}
		return payload.AccessToken, 0, nil
	}

	var payload struct {
		Error     string `json:"error"`
		ErrorDesc string `json:"error_description"`
	}
	_ = json.NewDecoder(limited).Decode(&payload)

	switch payload.Error {
	case "authorization_pending":
		return "", 0, &pollPending{reason: "authorization pending"}
	case "slow_down":
		return "", 10 * time.Second, &pollPending{reason: "device poll slowed down"}
	case "authorization_declined":
		return "", 0, errors.New("device authorization was declined")
	case "expired_token":
		return "", 0, errors.New("device authorization expired")
	default:
		return "", 0, fmt.Errorf("entra device token error: %s", payload.Error)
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
	parsed, err := url.Parse(strings.TrimRight(d.AuthorityURL, "/") + path)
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
