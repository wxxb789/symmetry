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

	return readMCPFrames(ctx, stdin, func(line []byte) error {
		return forwardMCPFrame(ctx, runtime, httpClient, endpoint, ensureToken, line, stdout)
	})
}

// readMCPFrames forwards each non-empty JSON-RPC line to handle until EOF,
// cancellation, or the first handler error. A blocking read is never left to
// finish on its own: cancellation closes a closable reader (os.Stdin included)
// so a signal-cancelled proxy exits instead of waiting for the next frame.
func readMCPFrames(ctx context.Context, stdin io.Reader, handle func([]byte) error) error {
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMCPFrameBytes)

	finished := make(chan error, 1)
	go func() {
		for scanner.Scan() {
			if err := ctx.Err(); err != nil {
				finished <- nil
				return
			}
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if err := handle(line); err != nil {
				finished <- err
				return
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			finished <- fmt.Errorf("mcp-proxy: read stdin: %w", err)
			return
		}
		finished <- nil
	}()

	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		// Readers that cannot be closed leave the scanner goroutine blocked until
		// the process exits; every real stdin is an *os.File and closes here.
		if closer, ok := stdin.(io.Closer); ok {
			_ = closer.Close()
		}
		return nil
	}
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
			scrubbed = enforceMCPStdioCap(scrubbed, frame, maxBytes)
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

// enforceMCPStdioCap applies ONE unified final-frame size policy to EVERY
// scrubbed JSON-RPC response shape (turns, outlines/sketch, events, sessions,
// memories, and error envelopes). If shrinking cannot preserve required fields
// within maxBytes, it returns a bounded per-request JSON-RPC error envelope
// (`-32602`) for that request instead of failing and terminating the stdio
// proxy loop.
func enforceMCPStdioCap(scrubbed []byte, reqFrame []byte, maxBytes int) []byte {
	if len(scrubbed) <= maxBytes {
		return scrubbed
	}
	var env map[string]any
	if err := json.Unmarshal(scrubbed, &env); err != nil {
		return buildBoundedMCPErrorEnvelope(extractRequestID(reqFrame), maxBytes)
	}
	reqID := env["id"]
	if reqID == nil {
		reqID = extractRequestID(reqFrame)
	}
	if _, isErr := env["error"]; isErr {
		return shrinkOrBuildMCPError(env, reqID, maxBytes)
	}
	result, ok := env["result"].(map[string]any)
	if !ok {
		return buildBoundedMCPErrorEnvelope(reqID, maxBytes)
	}
	if isErr, _ := result["isError"].(bool); isErr {
		return shrinkOrBuildMCPError(env, reqID, maxBytes)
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
		return encoded
	}
	// Step 2: Trim structuredContent collections cleanly across ALL response shapes
	// (`turns`, `outline`, `events`, `sessions`, `memories`) while preserving
	// documented provenance (`total_bytes`, `portal_path` on turns).
	if sc, ok := result["structuredContent"].(map[string]any); ok {
		sc["truncated"] = true
		if turns, ok := sc["turns"].([]any); ok && len(turns) > 0 {
			if fitted, ok := fitMCPTurnList(env, result, sc, turns, maxBytes); ok {
				return fitted
			}
			return buildBoundedMCPErrorEnvelope(reqID, maxBytes)
		}
		if fitted, ok := fitMCPCollectionShapes(env, sc, maxBytes); ok {
			return fitted
		}
	}
	return buildBoundedMCPErrorEnvelope(reqID, maxBytes)
}

func fitMCPTurnList(env, result, sc map[string]any, turns []any, maxBytes int) ([]byte, bool) {
	for _, item := range turns {
		turn, ok := item.(map[string]any)
		if !ok {
			continue
		}
		turn["truncated"] = true
		for _, field := range []string{"content_text", "snippet", "preview"} {
			if text, ok := turn[field].(string); ok && len(text) > 0 {
				if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
					return encoded, true
				}
				turn[field] = binarySearchUTF8Fit(env, turn, field, text, maxBytes)
			}
		}
	}
	if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
		return encoded, true
	}
	// Never drop turns while retaining Control's original next_cursor (or drop
	// trailing rows silently); caller emits a bounded per-request JSON-RPC -32602.
	return nil, false
}

func fitMCPCollectionShapes(env, sc map[string]any, maxBytes int) ([]byte, bool) {
	// Trim verbose text fields inside outline / events / sessions / memories
	// without dropping rows (dropping rows would desynchronize pagination or
	// silently skip results).
	for _, colKey := range []string{"outline", "events", "sessions", "memories"} {
		items, ok := sc[colKey].([]any)
		if !ok {
			continue
		}
		for i := range items {
			obj, ok := items[i].(map[string]any)
			if !ok {
				continue
			}
			if _, hasFiles := obj["files_touched"]; hasFiles {
				obj["files_touched"] = []any{}
			}
			if _, hasPayload := obj["payload"]; hasPayload {
				obj["payload"] = map[string]any{"truncated": true}
			}
			for _, tf := range []string{"body_markdown", "snippet", "preview", "summary_line", "title"} {
				if text, ok := obj[tf].(string); ok && len(text) > 0 {
					if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
						return encoded, true
					}
					obj[tf] = binarySearchUTF8Fit(env, obj, tf, text, maxBytes)
				}
			}
		}
		if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
			return encoded, true
		}
	}
	if _, hasFiles := sc["files_touched"]; hasFiles {
		sc["files_touched"] = []any{}
		if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
			return encoded, true
		}
	}
	return nil, false
}

func binarySearchUTF8Fit(env, target map[string]any, field, text string, maxBytes int) string {
	lo, hi := 0, len(text)
	best := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		cut := mid
		for cut > 0 && cut < len(text) && (text[cut]&0xc0) == 0x80 {
			cut--
		}
		target[field] = text[:cut]
		encoded, err := encodeMCPJSON(env)
		if err == nil && len(encoded) <= maxBytes {
			best = text[:cut]
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best
}

func shrinkOrBuildMCPError(env map[string]any, reqID any, maxBytes int) []byte {
	if errObj, ok := env["error"].(map[string]any); ok {
		if msg, ok := errObj["message"].(string); ok {
			errObj["message"] = binarySearchUTF8Fit(env, errObj, "message", msg, maxBytes)
			if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
				return encoded
			}
		}
	}
	return buildBoundedMCPErrorEnvelope(reqID, maxBytes)
}

func extractRequestID(reqFrame []byte) any {
	var req struct {
		ID any `json:"id"`
	}
	if err := json.Unmarshal(reqFrame, &req); err != nil {
		return nil
	}
	return req.ID
}

func buildBoundedMCPErrorEnvelope(reqID any, maxBytes int) []byte {
	msg := "response exceeds max_bytes after redaction"
	env := map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error": map[string]any{
			"code":    -32602,
			"message": msg,
		},
	}
	if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
		return encoded
	}
	errObj := env["error"].(map[string]any)
	errObj["message"] = binarySearchUTF8Fit(env, errObj, "message", msg, maxBytes)
	if encoded, err := encodeMCPJSON(env); err == nil && len(encoded) <= maxBytes {
		return encoded
	}
	// Absolute minimum valid JSON-RPC error envelope when even id + short message is tight.
	env["id"] = nil
	errObj["message"] = ""
	encoded, _ := encodeMCPJSON(env)
	return encoded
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
