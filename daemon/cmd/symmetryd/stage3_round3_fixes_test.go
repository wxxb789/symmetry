package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P0-1: activeRunIDsLoader MUST fail closed on SQLite read errors (never
// treating a DB read failure as "no active runs" and evicting active secrets),
// and shared credentials registered by multiple runs MUST retain every active
// run reference so stopping one run does not evict a credential still used by
// another active run.
func TestScrubCustodyFailsClosedOnLivenessErrorAndPreservesMultiRunReferences(t *testing.T) {
	t.Run("liveness_error_suppresses_eviction", func(t *testing.T) {
		tmpDir := t.TempDir()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		var livenessErr error
		activeRuns := map[string]struct{}{"run-live": {}}
		c := &scrubCustody{
			path: filepath.Join(tmpDir, "runtime", "scrub-custody-failclosed.enc"),
			key:  deriveScrubCustodyKey("scope-fc", "sym_inst_fc"),
			now:  func() time.Time { return now },
			activeRunIDs: func() (map[string]struct{}, error) {
				if livenessErr != nil {
					return nil, livenessErr
				}
				return activeRuns, nil
			},
		}
		if err := c.RecordForRun("run-live", []string{"pinned_secret_must_survive_db_err"}, time.Minute); err != nil {
			t.Fatalf("RecordForRun: %v", err)
		}

		// Advance clock past TTL and inject a SQLite read failure in activeRunIDsLoader.
		now = now.Add(2 * time.Hour)
		livenessErr = errors.New("sqlite busy/read failure")
		vals, err := c.ActiveValues()
		if err != nil {
			t.Fatalf("ActiveValues: %v", err)
		}
		if len(vals) != 1 || vals[0] != "pinned_secret_must_survive_db_err" {
			t.Fatalf("expected active credential to survive liveness read error, got %v", vals)
		}
	})

	t.Run("multi_run_shared_credential_survives_first_run_stopping", func(t *testing.T) {
		tmpDir := t.TempDir()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		activeRuns := map[string]struct{}{"run-a": {}, "run-b": {}}
		c := &scrubCustody{
			path: filepath.Join(tmpDir, "runtime", "scrub-custody-multirun.enc"),
			key:  deriveScrubCustodyKey("scope-mr", "sym_inst_mr"),
			now:  func() time.Time { return now },
			activeRunIDs: func() (map[string]struct{}, error) {
				return activeRuns, nil
			},
		}
		if err := c.RecordForRun("run-a", []string{"shared_team_secret_ab"}, time.Minute); err != nil {
			t.Fatalf("RecordForRun run-a: %v", err)
		}
		if err := c.RecordForRun("run-b", []string{"shared_team_secret_ab"}, time.Minute); err != nil {
			t.Fatalf("RecordForRun run-b: %v", err)
		}

		// run-b stops (the latest registered RunID), while run-a is still active!
		delete(activeRuns, "run-b")
		now = now.Add(2 * time.Hour)
		vals, err := c.ActiveValues()
		if err != nil {
			t.Fatalf("ActiveValues: %v", err)
		}
		if len(vals) != 1 || vals[0] != "shared_team_secret_ab" {
			t.Fatalf("shared credential evicted while run-a still active: %v", vals)
		}
	})
}

// P1-11: mcp-proxy MUST re-encode scrubbed JSON-RPC replies with
// SetEscapeHTML(false) so `<`, `>`, `&` characters near `max_bytes` do not
// expand past the requested cap, AND enforce the final stdio-encoded byte
// length against `max_bytes`.
func TestMCPProxyPreservesHTMLCharsAndEnforcesMaxBytesOnStdio(t *testing.T) {
	const (
		recallToken = "sym_recall_token_p111"
		maxBytes    = 512
	)
	// Build a Control reply containing many `<>&` characters whose exact UTF-8
	// JSON size is just below maxBytes (512). With Go's default json.Marshal
	// HTML escaping (`\u003c`, `\u003e`, `\u0026`), the 50 `<>&` characters
	// would expand by 50 * 5 = +250 bytes and exceed 512 bytes!
	htmlBody := strings.Repeat("<>&", 55) // 165 bytes raw; would be 990 bytes if HTML-escaped!
	controlReplyObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": ""}},
			"structuredContent": map[string]any{
				"turns": []map[string]any{{
					"turn_id":         "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
					"session_id":      "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
					"incarnation_seq": 1,
					"turn_seq":        1,
					"content_text":    htmlBody,
					"truncated":       false,
				}},
				"truncated": false,
			},
			"isError": false,
		},
	}
	controlReply, err := encodeMCPJSON(controlReplyObj)
	if err != nil {
		t.Fatalf("encodeMCPJSON: %v", err)
	}
	if len(controlReply) > maxBytes {
		t.Fatalf("test fixture reply (%d bytes) must be <= %d", len(controlReply), maxBytes)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/recall-tokens":
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      recallToken,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case "/mcp/symmetry":
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(controlReply)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	tmpDir := t.TempDir()
	rt := openTestDaemonRuntime(t, filepath.Join(tmpDir, "member.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_p111")

	var stdout bytes.Buffer
	reqLine := `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"symmetry_get_turn","arguments":{"turn_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","max_bytes":512}}}` + "\n"
	if err := serveMCPProxy(context.Background(), rt, defaultMCPPath, 3600, strings.NewReader(reqLine), &stdout); err != nil {
		t.Fatalf("serveMCPProxy: %v", err)
	}

	line := bytes.TrimSuffix(stdout.Bytes(), []byte("\n"))
	if len(line) > maxBytes {
		t.Fatalf("stdio reply length %d exceeds max_bytes %d: %s", len(line), maxBytes, line)
	}
	if bytes.Contains(line, []byte(`\u003c`)) || bytes.Contains(line, []byte(`\u003e`)) || bytes.Contains(line, []byte(`\u0026`)) {
		t.Fatalf("stdio reply HTML-escaped <>& characters: %s", line)
	}
	if !bytes.Contains(line, []byte("<>&")) {
		t.Fatalf("stdio reply lost literal <>& content: %s", line)
	}

	// Also verify that if redaction marker expansion pushes a near-cap reply
	// over max_bytes, mcp-proxy trims it cleanly to stay strictly <= max_bytes.
	const shortSecret = "sec_xy" // 6 bytes; expands to "[REDACTED:SECRET]" (17 bytes) -> +11 bytes per occurrence
	if err := rt.registerTeamSecret(shortSecret); err != nil {
		t.Fatalf("registerTeamSecret: %v", err)
	}
	expandObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": "symmetry_get_turn count=1 truncated=false"}},
			"structuredContent": map[string]any{
				"turns": []map[string]any{{
					"turn_id":         "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
					"session_id":      "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
					"incarnation_seq": 1,
					"turn_seq":        1,
					"content_text":    strings.Repeat(shortSecret+" ", 20),
					"truncated":       false,
				}},
				"truncated": false,
			},
			"isError": false,
		},
	}
	controlReply, err = encodeMCPJSON(expandObj)
	if err != nil {
		t.Fatalf("encodeMCPJSON expandObj: %v", err)
	}
	stdout.Reset()
	reqLine = `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"symmetry_get_turn","arguments":{"turn_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","max_bytes":512}}}` + "\n"
	if err := serveMCPProxy(context.Background(), rt, defaultMCPPath, 3600, strings.NewReader(reqLine), &stdout); err != nil {
		t.Fatalf("serveMCPProxy expand case: %v", err)
	}
	line = bytes.TrimSuffix(stdout.Bytes(), []byte("\n"))
	if len(line) > maxBytes {
		t.Fatalf("redaction-expanded stdio reply length %d exceeds max_bytes %d: %s", len(line), maxBytes, line)
	}
	if bytes.Contains(line, []byte(shortSecret)) {
		t.Fatalf("redaction-expanded stdio reply leaked secret: %s", line)
	}
}
