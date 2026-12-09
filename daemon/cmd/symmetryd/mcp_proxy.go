package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
)

const (
	defaultMCPPath           = "/mcp/symmetry"
	defaultRecallTokenTTL    = 3600
	recallTokenRefreshMargin = 60 * time.Second
	maxMCPFrameBytes         = 1 << 20
	mcpHTTPTimeout           = 30 * time.Second
)

// ErrMCPAutomationRefused is returned when an automation instance attempts to
// run the member-only Recall MCP proxy.
var ErrMCPAutomationRefused = errors.New("mcp-proxy: Recall MCP is member-only; automation instances are refused")

func runMCPProxy(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("mcp-proxy", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	mcpPath := flags.String("path", defaultMCPPath, "Control MCP JSON-RPC endpoint path")
	tokenTTL := flags.Int("token-ttl", defaultRecallTokenTTL, "recall token lifetime in seconds (60-43200)")
	if err := flags.Parse(args); err != nil {
		return err
	}

	loaded, err := config.Load()
	if err != nil {
		return err
	}
	if *statePath != "" {
		loaded.StatePath = *statePath
	}

	runtime, err := openRuntimeAt(ctx, loaded.StatePath)
	if err != nil {
		return err
	}
	defer runtime.close()

	return serveMCPProxy(ctx, runtime, *mcpPath, *tokenTTL, stdin, stdout)
}

func serveMCPProxy(
	ctx context.Context,
	runtime *daemonRuntime,
	mcpPath string,
	tokenTTL int,
	stdin io.Reader,
	stdout io.Writer,
) error {
	if runtime == nil || runtime.enrollment == nil {
		return errors.New("mcp-proxy: daemon is not enrolled")
	}
	if runtime.enrollment.InstanceKind != "member" {
		return ErrMCPAutomationRefused
	}
	if stdin == nil {
		stdin = os.Stdin
	}
	if mcpPath == "" {
		mcpPath = defaultMCPPath
	}
	if tokenTTL < 60 || tokenTTL > 43200 {
		tokenTTL = defaultRecallTokenTTL
	}

	endpoint, err := buildMCPEndpoint(runtime.enrollment.ControlURL, mcpPath)
	if err != nil {
		return err
	}

	httpClient := &http.Client{
		Timeout: mcpHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var (
		cachedToken string
		expiresAt   time.Time
	)
	ensureToken := func(forceRefresh bool) (string, error) {
		if !forceRefresh && cachedToken != "" && (expiresAt.IsZero() || time.Until(expiresAt) > recallTokenRefreshMargin) {
			return cachedToken, nil
		}
		minted, err := runtime.client.MintRecallToken(ctx, runtime.token, tokenTTL)
		if err != nil {
			return "", fmt.Errorf("mcp-proxy: mint recall token: %w", err)
		}
		// P2-7: Register the minted Recall token in the daemon's scrubbing
		// boundary so MCP replies can never echo the active bearer token.
		if err := runtime.registerTeamSecret(minted.Token); err != nil {
			return "", fmt.Errorf("mcp-proxy: register recall token in scrub boundary: %w", err)
		}
		cachedToken = minted.Token
		expiresAt = minted.ExpiresAt
		return cachedToken, nil
	}

	// Mint up front so revoked/automation rejections surface immediately on
	// startup rather than waiting for the first JSON-RPC frame.
	if _, err := ensureToken(false); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMCPFrameBytes)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := forwardMCPFrame(ctx, runtime, httpClient, endpoint, ensureToken, line, stdout); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("mcp-proxy: read stdin: %w", err)
	}
	return nil
}

func buildMCPEndpoint(baseURL, mcpPath string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("mcp-proxy: parse control URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("mcp-proxy: control URL must use http or https")
	}
	if !strings.HasPrefix(mcpPath, "/") {
		mcpPath = "/" + mcpPath
	}
	endpoint := *parsed
	endpoint.Path = strings.TrimRight(parsed.Path, "/") + mcpPath
	endpoint.RawQuery = ""
	return endpoint.String(), nil
}

func forwardMCPFrame(
	ctx context.Context,
	runtime *daemonRuntime,
	httpClient *http.Client,
	endpoint string,
	ensureToken func(forceRefresh bool) (string, error),
	frame []byte,
	stdout io.Writer,
) error {
	for attempt := range 2 {
		token, err := ensureToken(attempt > 0)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(frame))
		if err != nil {
			return err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("accept", "application/json")
		req.Header.Set("authorization", "Bearer "+token)

		resp, err := httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("mcp-proxy: post %s: %w", endpoint, err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxMCPFrameBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("mcp-proxy: read response: %w", readErr)
		}
		if len(body) > maxMCPFrameBytes {
			return fmt.Errorf("mcp-proxy: response exceeds %d bytes", maxMCPFrameBytes)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue
		}
		if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("mcp-proxy: control rejected MCP call (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			return nil
		}
		// P2-7: Refresh active team secrets and route every JSON-RPC reply
		// through the mandatory Goal 0012 pre-emission scrubbing boundary
		// before writing to stdio. Fail closed if refresh or scrubbing fails.
		if err := runtime.refreshScrubRegistry(); err != nil {
			return fmt.Errorf("mcp-proxy: refresh scrub boundary: %w", err)
		}
		scrubbed, err := runtime.scrubStructured(trimmed)
		if err != nil {
			return fmt.Errorf("mcp-proxy: scrub MCP reply: %w", err)
		}
		if maxBytes, capped := requestedMCPCapBytes(frame); capped && len(scrubbed) > maxBytes {
			scrubbed, err = enforceMCPStdioCap(scrubbed, maxBytes)
			if err != nil {
				return fmt.Errorf("mcp-proxy: enforce max_bytes cap (%d): %w", maxBytes, err)
			}
		}
		if _, err := stdout.Write(append(scrubbed, '\n')); err != nil {
			return fmt.Errorf("mcp-proxy: write stdout: %w", err)
		}
		return nil
	}
	return errors.New("mcp-proxy: recall token rejected after refresh")
}

// requestedMCPCapBytes inspects an outgoing JSON-RPC `tools/call` request
// frame and returns the effective wire byte cap enforced for the tool reply.
// For `symmetry_get_turn`, an explicit `arguments.max_bytes` overrides the
// default 16 KiB tool ceiling down to the requested cap.
func requestedMCPCapBytes(frame []byte) (int, bool) {
	var req struct {
		Method string `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &req); err != nil || req.Method != "tools/call" || req.Params.Name == "" {
		return 0, false
	}
	limit := mcpToolWireLimit(req.Params.Name)
	if req.Params.Name == "symmetry_get_turn" {
		if rawMax, ok := req.Params.Arguments["max_bytes"]; ok {
			switch v := rawMax.(type) {
			case float64:
				if v > 0 && v == float64(int(v)) && int(v) < limit {
					limit = int(v)
				}
			}
		}
	}
	return limit, true
}

func mcpToolWireLimit(name string) int {
	switch name {
	case "symmetry_recall":
		return 3072
	case "symmetry_search_sessions":
		return 4096
	case "symmetry_search_turns":
		return 3072
	case "symmetry_search_memories":
		return 3072
	case "symmetry_get_turn":
		return 16384
	case "symmetry_sketch":
		return 2048
	case "symmetry_scan":
		return 3072
	case "symmetry_get_room_turns":
		return 12288
	default:
		return 3072
	}
}

// enforceMCPStdioCap shrinks an already-scrubbed JSON-RPC reply when
// redaction-marker expansion pushes the final stdio-encoded bytes past
// maxBytes, preserving valid JSON-RPC envelope structure and turn provenance
// where possible and failing closed if even the minimal envelope cannot fit.
func enforceMCPStdioCap(scrubbed []byte, maxBytes int) ([]byte, error) {
	if len(scrubbed) <= maxBytes {
		return scrubbed, nil
	}
	var env map[string]any
	if err := json.Unmarshal(scrubbed, &env); err != nil {
		return nil, fmt.Errorf("decode scrubbed reply: %w", err)
	}
	if _, isErr := env["error"]; isErr {
		return scrubbed, nil
	}
	result, ok := env["result"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("scrubbed MCP reply (%d bytes) exceeds cap %d", len(scrubbed), maxBytes)
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return scrubbed, nil
	}
	// Step 1: Clear summary text inside result.content[].text.
	if content, ok := result["content"].([]any); ok {
		for _, item := range content {
			if obj, ok := item.(map[string]any); ok {
				if _, hasText := obj["text"]; hasText {
					obj["text"] = ""
				}
			}
		}
	}
	if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
		return encoded, nil
	}
	// Step 2: Trim structuredContent.turns[*].content_text / snippet to fit
	// while marking truncated=true and preserving provenance fields.
	if sc, ok := result["structuredContent"].(map[string]any); ok {
		sc["truncated"] = true
		if turns, ok := sc["turns"].([]any); ok && len(turns) > 0 {
			for _, item := range turns {
				turn, ok := item.(map[string]any)
				if !ok {
					continue
				}
				turn["truncated"] = true
				for _, field := range []string{"content_text", "snippet"} {
					if text, ok := turn[field].(string); ok && len(text) > 0 {
						if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
							return encoded, nil
						}
						// Binary search longest UTF-8 prefix that fits maxBytes.
						lo, hi := 0, len(text)
						best := ""
						for lo <= hi {
							mid := (lo + hi) / 2
							cut := mid
							for cut > 0 && cut < len(text) && (text[cut]&0xc0) == 0x80 {
								cut--
							}
							turn[field] = text[:cut]
							encoded, err := encodeMCPJSON(env)
							if err == nil && len(encoded) <= maxBytes {
								best = text[:cut]
								lo = mid + 1
							} else {
								hi = mid - 1
							}
						}
						turn[field] = best
					}
				}
			}
			if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
				return encoded, nil
			}
			// Last resort: minimal provenance for first turn only.
			if first, ok := turns[0].(map[string]any); ok {
				minimal := map[string]any{"truncated": true}
				for _, k := range []string{"turn_id", "session_id", "incarnation_seq", "turn_seq"} {
					if v, exists := first[k]; exists {
						minimal[k] = v
					}
				}
				reduced := map[string]any{"turns": []any{minimal}, "truncated": true}
				if cursor, ok := sc["next_cursor"]; ok {
					reduced["next_cursor"] = cursor
				}
				result["structuredContent"] = reduced
				if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
					return encoded, nil
				}
			}
		}
	}
	return nil, fmt.Errorf("scrubbed MCP reply cannot fit max_bytes=%d", maxBytes)
}

func encodeMCPJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
