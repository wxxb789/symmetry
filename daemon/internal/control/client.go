// Package control is the daemon's HTTPS client for the v2 control plane.
package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 1 << 20

// APIError is a non-2xx control response with its machine-readable code.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("control rejected request (%d %s)", e.Status, e.Code)
	}
	return fmt.Sprintf("control rejected request (%d)", e.Status)
}

// AuthConfig is the public Entra configuration returned by Control.
type AuthConfig struct {
	SchemaVersion string   `json:"schema_version"`
	AuthorityURL  string   `json:"authority_url"`
	ClientID      string   `json:"client_id"`
	TenantID      string   `json:"tenant_id"`
	BrowserScopes []string `json:"browser_scopes"`
	EnrollScope   string   `json:"enroll_scope"`
	JWKSURL       string   `json:"jwks_url,omitempty"`
}

// EnrollAttrs is the machine identity submitted during enrollment.
type EnrollAttrs struct {
	InstanceKind       string `json:"instance_kind"`
	Hostname           string `json:"hostname"`
	OS                 string `json:"os"`
	Arch               string `json:"arch"`
	MachineFingerprint string `json:"machine_fingerprint"`
}

// EnrollResult is the durable instance credential issued by Control.
type EnrollResult struct {
	SchemaVersion  string    `json:"schema_version"`
	InstanceID     string    `json:"instance_id"`
	InstanceToken  string    `json:"instance_token"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
}

type enrollRequest struct {
	SchemaVersion string `json:"schema_version"`
	AccessToken   string `json:"access_token"`
	EnrollAttrs
}

// Client calls the v2 HTTP API.
type Client struct {
	baseURL *url.URL
	http    *http.Client
}

// New validates the control URL and builds a redirect-free client.
func New(baseURL string) (*Client, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse control URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("control URL must use http or https")
	}
	if parsed.Scheme == "http" && !isLoopback(parsed.Hostname()) {
		return nil, errors.New("control URL must use https outside loopback development")
	}

	return &Client{
		baseURL: parsed,
		http: &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// AuthConfig fetches the pinned tenant and public client configuration.
func (c *Client) AuthConfig(ctx context.Context) (*AuthConfig, error) {
	var config AuthConfig
	if err := c.getJSON(ctx, "/api/v2/auth/config", &config); err != nil {
		return nil, err
	}
	return &config, nil
}

// Enroll exchanges a delegated v2 API access token for a durable instance token.
func (c *Client) Enroll(ctx context.Context, accessToken string, attrs EnrollAttrs) (*EnrollResult, error) {
	payload, err := json.Marshal(enrollRequest{
		SchemaVersion: "symmetry.v2.enroll_request",
		AccessToken:   accessToken,
		EnrollAttrs:   attrs,
	})
	if err != nil {
		return nil, err
	}

	var result EnrollResult
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/instances/enroll", payload, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) getJSON(ctx context.Context, path string, target any) error {
	return c.doJSON(ctx, http.MethodGet, path, nil, target)
}

func (c *Client) doJSON(ctx context.Context, method, path string, body []byte, target any) error {
	endpoint := c.baseURL.JoinPath(path)

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), reader)
	if err != nil {
		return err
	}
	request.Header.Set("accept", "application/json")
	if body != nil {
		request.Header.Set("content-type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("control request %s: %w", path, err)
	}
	defer response.Body.Close()

	limited := io.LimitReader(response.Body, maxResponseBytes)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var errorBody struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.NewDecoder(limited).Decode(&errorBody)
		code := errorBody.Code
		if code == "" {
			code = errorBody.Error
		}
		return &APIError{Status: response.StatusCode, Code: code}
	}

	if target == nil {
		return nil
	}
	if err := json.NewDecoder(limited).Decode(target); err != nil {
		return fmt.Errorf("decode %s: %w", strings.TrimSpace(path), err)
	}
	return nil
}
