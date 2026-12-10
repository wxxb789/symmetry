package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// P1-11: Unified final-frame size policy in mcp-proxy across ALL response shapes
// (outline/sketch, events, sessions, error envelopes) and keeping the stdio loop
// alive when an individual request expands past max_bytes after redaction.
func TestMCPProxyUnifiedFramePolicyKeepsStdioLoopAliveAcrossNonTurnShapes(t *testing.T) {
	const (
		recallToken = "sym_recall_token_r4_p111"
		shortSecret = "sec_r4" // 6 bytes -> "[REDACTED:SECRET]" (17 bytes, +11 bytes per hit)
	)

	// Reply 1: symmetry_sketch (outline shape) whose redaction expansion pushes
	// the frame well over symmetry_sketch's 2048B ceiling (and even over a tight
	// impossible envelope if it couldn't trim), MUST stay <= 2048B without
	// terminating the stdio proxy loop!
	outlineItems := make([]map[string]any, 0, 12)
	for i := range 12 {
		outlineItems = append(outlineItems, map[string]any{
			"turn_id":  "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
			"turn_seq": i + 1,
			"role":     "user",
			"preview":  strings.Repeat(shortSecret+" ", 18),
		})
	}
	sketchReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      101,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": "symmetry_sketch count=12"}},
			"structuredContent": map[string]any{
				"session_id":      "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
				"incarnation_seq": 1,
				"outline":         outlineItems,
				"truncated":       false,
			},
			"isError": false,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reply 2: oversized JSON-RPC error envelope for symmetry_get_turn with
	// max_bytes=512 -> MUST be capped <= 512B (never bypassing size check).
	oversizedErrReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      102,
		"error": map[string]any{
			"code":    -32602,
			"message": strings.Repeat("err_"+shortSecret+" ", 60),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reply 3: unshrinkable non-turn shape (unknown object without trimmable
	// arrays) exceeding cap -> MUST emit a bounded per-request JSON-RPC error
	// instead of crashing the stdio loop!
	unshrinkableReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      103,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": ""}},
			"structuredContent": map[string]any{
				"opaque_blob": strings.Repeat(shortSecret+" ", 400),
			},
			"isError": false,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reply 4: follow-up ping proving the stdio loop stayed alive after #101..#103!
	pingReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      104,
		"result":  map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}

	callNum := 0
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
			callNum++
			w.Header().Set("content-type", "application/json")
			switch callNum {
			case 1:
				_, _ = w.Write(sketchReply)
			case 2:
				_, _ = w.Write(oversizedErrReply)
			case 3:
				_, _ = w.Write(unshrinkableReply)
			default:
				_, _ = w.Write(pingReply)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rt := openTestDaemonRuntime(t, filepath.Join(t.TempDir(), "member.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_r4")
	if err := rt.registerTeamSecret(shortSecret); err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":"symmetry_sketch","arguments":{"session_id":"bbbbbbbb-bbbb-4bbb-8bbb-000000000001"}}}`,
		`{"jsonrpc":"2.0","id":102,"method":"tools/call","params":{"name":"symmetry_get_turn","arguments":{"turn_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","max_bytes":512}}}`,
		`{"jsonrpc":"2.0","id":103,"method":"tools/call","params":{"name":"symmetry_search_sessions","arguments":{"query":"x"}}}`,
		`{"jsonrpc":"2.0","id":104,"method":"ping","params":{}}`,
	}, "\n") + "\n"

	var stdout bytes.Buffer
	if err := serveMCPProxy(context.Background(), rt, defaultMCPPath, 3600, strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("serveMCPProxy must NOT terminate loop on per-request cap overflow, got %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses (loop stayed alive), got %d:\n%s", len(lines), stdout.String())
	}

	// Response 1: symmetry_sketch <= 2048B and secret scrubbed.
	if len(lines[0]) > 2048 {
		t.Fatalf("sketch reply (%d bytes) exceeded 2048 cap", len(lines[0]))
	}
	if strings.Contains(lines[0], shortSecret) {
		t.Fatalf("sketch reply leaked secret")
	}

	// Response 2: error envelope capped <= 512B.
	if len(lines[1]) > 512 {
		t.Fatalf("error envelope (%d bytes) exceeded 512 cap: %s", len(lines[1]), lines[1])
	}
	var env2 map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &env2); err != nil || env2["error"] == nil {
		t.Fatalf("expected valid JSON-RPC error envelope for #102, got %s", lines[1])
	}

	// Response 3: unshrinkable non-turn shape returned per-request -32602 error <= 4096B.
	if len(lines[2]) > 4096 {
		t.Fatalf("unshrinkable reply (%d bytes) exceeded 4096 cap", len(lines[2]))
	}
	var env3 map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &env3); err != nil || env3["error"] == nil {
		t.Fatalf("expected per-request JSON-RPC error for #103, got %s", lines[2])
	}

	// Response 4: ping succeeded proving stdio loop survived!
	var env4 map[string]any
	if err := json.Unmarshal([]byte(lines[3]), &env4); err != nil || env4["id"] != float64(104) || env4["result"] == nil {
		t.Fatalf("expected valid ping reply for #104, got %s", lines[3])
	}
}

// P1-11: Paginated 2-row response with `next_cursor: "2"` that expands over
// max_bytes after redaction MUST return bounded per-request JSON-RPC -32602
// (NEVER silently drop row 2 while retaining next_cursor: "2"!) and MUST keep
// the stdio proxy loop alive for the next request.
func TestMCPProxyPaginatedOverflowReturns32602WithoutDroppingRows(t *testing.T) {
	const (
		recallToken = "sym_recall_token_r5_p111"
		shortSecret = "sec_r5"
	)

	// Build a 2-row symmetry_get_turn / turns page whose provenance + two rows
	// exceed a tight max_bytes=512 after secret redaction even when text is empty.
	twoRowTurnsReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      201,
		"result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": "two rows"}},
			"structuredContent": map[string]any{
				"turns": []map[string]any{
					{
						"turn_id":         "aaaaaaaa-aaaa-4aaa-8aaa-000000000001",
						"session_id":      "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
						"incarnation_seq": 1,
						"turn_seq":        1,
						"total_bytes":     100,
						"portal_path":     "/portal/archive/bbbbbbbb-bbbb-4bbb-8bbb-000000000001?incarnation=1#turn-1",
						"content_text":    strings.Repeat(shortSecret+" ", 20),
					},
					{
						"turn_id":         "aaaaaaaa-aaaa-4aaa-8aaa-000000000002",
						"session_id":      "bbbbbbbb-bbbb-4bbb-8bbb-000000000001",
						"incarnation_seq": 1,
						"turn_seq":        2,
						"total_bytes":     100,
						"portal_path":     "/portal/archive/bbbbbbbb-bbbb-4bbb-8bbb-000000000001?incarnation=1#turn-2",
						"content_text":    strings.Repeat(shortSecret+" ", 20),
					},
				},
				"next_cursor": "2",
				"truncated":   false,
			},
			"isError": false,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	pingReply, err := encodeMCPJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      202,
		"result":  map[string]any{"ok": true},
	})
	if err != nil {
		t.Fatal(err)
	}

	callNum := 0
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
			callNum++
			w.Header().Set("content-type", "application/json")
			if callNum == 1 {
				_, _ = w.Write(twoRowTurnsReply)
			} else {
				_, _ = w.Write(pingReply)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	rt := openTestDaemonRuntime(t, filepath.Join(t.TempDir(), "member.db"), server.URL, "11111111-1111-4111-8111-111111111111", "member", "sym_inst_r5")
	if err := rt.registerTeamSecret(shortSecret); err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":201,"method":"tools/call","params":{"name":"symmetry_get_turn","arguments":{"turn_id":"aaaaaaaa-aaaa-4aaa-8aaa-000000000001","max_bytes":512}}}`,
		`{"jsonrpc":"2.0","id":202,"method":"ping","params":{}}`,
	}, "\n") + "\n"

	var stdout bytes.Buffer
	if err := serveMCPProxy(context.Background(), rt, defaultMCPPath, 3600, strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("serveMCPProxy terminated loop: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines), stdout.String())
	}
	if len(lines[0]) > 512 {
		t.Fatalf("response 1 exceeded 512B cap: %d bytes", len(lines[0]))
	}
	var env1 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &env1); err != nil {
		t.Fatalf("invalid json response 1: %v", err)
	}
	errObj, ok := env1["error"].(map[string]any)
	if !ok || errObj["code"] != float64(-32602) {
		t.Fatalf("expected JSON-RPC -32602 (never drop row 2 while returning next_cursor=2!), got: %s", lines[0])
	}
	var env2 map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &env2); err != nil || env2["id"] != float64(202) || env2["result"] == nil {
		t.Fatalf("expected live follow-up ping reply for #202, got: %s", lines[1])
	}
}
