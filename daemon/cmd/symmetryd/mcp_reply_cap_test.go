package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func mcpRequest(tool string, maxBytes int) []byte {
	args := map[string]any{}
	if maxBytes > 0 {
		args["max_bytes"] = maxBytes
	}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	return raw
}

func mcpResult(structured map[string]any) []byte {
	raw, _ := encodeMCPJSON(map[string]any{"jsonrpc": "2.0", "id": 7, "result": map[string]any{
		"content": []any{map[string]any{"type": "text", "text": strings.Repeat("summary ", 100)}}, "structuredContent": structured,
	}})
	return raw
}

// Every reply shape is held to the request's wire limit as one JSON-RPC line.
func TestRepliesNeverExceedTheRequestByteCap(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("<é&> ", 2000)
	rows := func(key, field string) map[string]any {
		return map[string]any{key: []any{map[string]any{field: long}, map[string]any{field: long}}}
	}
	cases := map[string]struct {
		request, reply []byte
		limit          int
		// trimmed replies keep every row; the others are per-request errors.
		trimmed bool
	}{
		"turns honour max_bytes":     {mcpRequest("symmetry_get_turn", 900), mcpResult(rows("turns", "content_text")), 900, true},
		"sketch has a fixed limit":   {mcpRequest("symmetry_sketch", 0), mcpResult(rows("outline", "title")), 2048, true},
		"sessions":                   {mcpRequest("symmetry_search_sessions", 0), mcpResult(rows("sessions", "snippet")), 4096, true},
		"memories":                   {mcpRequest("symmetry_search_memories", 0), mcpResult(rows("memories", "body_markdown")), 3072, true},
		"events drop their payloads": {mcpRequest("symmetry_scan", 0), mcpResult(map[string]any{"events": []any{map[string]any{"payload": long}}}), 3072, true},
		"tool error message": {mcpRequest("symmetry_recall", 0),
			[]byte(`{"jsonrpc":"2.0","id":7,"error":{"code":-32000,"message":"` + strings.Repeat("x", 5000) + `"}}`), 3072, false},
		"untrimmable result": {mcpRequest("symmetry_recall", 0), mcpResult(map[string]any{"blob": long}), 3072, false},
		"cursor page that cannot keep its rows": {mcpRequest("symmetry_get_turn", 200), mcpResult(map[string]any{
			"next_cursor": "c2", "turns": []any{map[string]any{"id": long[:150]}, map[string]any{"id": long[:150]}},
		}), 200, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limit, capped := requestedMCPCapBytes(test.request)
			if !capped || limit != test.limit || len(test.reply) <= limit {
				t.Fatalf("limit = %d capped=%v reply=%d bytes", limit, capped, len(test.reply))
			}
			got := enforceMCPStdioCap(test.reply, test.request, limit)
			var envelope struct {
				ID     int `json:"id"`
				Result *struct {
					Structured map[string]any `json:"structuredContent"`
				} `json:"result"`
				Error *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if len(got) > limit || json.Unmarshal(got, &envelope) != nil || envelope.ID != 7 {
				t.Fatalf("reply of %d bytes (limit %d): %s", len(got), limit, got)
			}
			switch {
			case test.trimmed:
				if envelope.Result == nil {
					t.Fatalf("result replaced by error: %s", got)
				}
				for key, value := range envelope.Result.Structured {
					if list, ok := value.([]any); ok && len(list) == 0 {
						t.Fatalf("rows of %s dropped", key)
					}
				}
			case envelope.Error == nil || envelope.Result != nil:
				t.Fatalf("want a JSON-RPC error: %s", got)
			case name != "tool error message" && envelope.Error.Code != -32602:
				t.Fatalf("code = %s", strconv.Itoa(envelope.Error.Code))
			}
		})
	}
}

func TestRepliesAreNotHTMLEscaped(t *testing.T) {
	t.Parallel()
	raw, err := encodeMCPJSON(map[string]string{"text": "<a>&"})
	if err != nil || string(raw) != `{"text":"<a>&"}` {
		t.Fatalf("encoded = %s %v", raw, err)
	}
}
