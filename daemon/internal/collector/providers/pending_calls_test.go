package providers_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type dialect struct {
	path   string
	header func(cwd string) []obj
	call   func(cwd, id string) obj
	result func(cwd, id string) obj
}

var dialects = map[string]dialect{
	"claude_code": {
		path:   "s/claude.jsonl",
		header: func(string) []obj { return nil },
		call: func(cwd, id string) obj {
			return claude("s", cwd, "assistant", []obj{toolUse(id, "Read", obj{"file_path": "a.go"})})
		},
		result: func(cwd, id string) obj { return claude("s", cwd, "user", []obj{toolResult(id, "RESULT "+id)}) },
	},
	"codex": {
		path:   "s/codex.jsonl",
		header: func(cwd string) []obj { return []obj{codexMeta("s", cwd)} },
		call:   func(_, id string) obj { return codexCall(id, "read_file", obj{"path": "a.go"}) },
		result: func(_, id string) obj { return codexOutput(id, "RESULT "+id) },
	},
	"pi": {
		path:   ".pi/s.jsonl",
		header: func(cwd string) []obj { return []obj{piSession("s", cwd)} },
		call: func(_, id string) obj {
			return piMessage(obj{"role": "assistant", "content": []obj{{"type": "toolCall", "id": id, "name": "read", "arguments": obj{"path": "a.go"}}}})
		},
		result: func(_, id string) obj {
			return piMessage(obj{"role": "toolResult", "toolCallId": id, "content": []obj{{"type": "text", "text": "RESULT " + id}}})
		},
	},
}

func TestCompletedCallsDoNotEvictPendingOnesAndOverflowIsReported(t *testing.T) {
	t.Parallel()
	for name, d := range dialects {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, root, "a.go")
			records := append(d.header(root), d.call(root, "old"))
			for i := range 257 {
				id := fmt.Sprint("done-", i)
				records = append(records, d.call(root, id), d.result(root, id))
			}
			write(t, root, d.path, records...)
			e := newEnv(t, root)
			// Only the last result needs the ad-hoc path proof, which is what
			// reveals an evicted call; proving every result is slow.
			e.auth.origin = collector.OriginSymmetryRun
			e.sync()
			e.auth.origin = collector.OriginLocalAdhoc
			write(t, root, d.path, d.result(root, "old"))
			e.sync()
			if last := e.wire.turns[len(e.wire.turns)-1]; last.ContentText != "RESULT old" {
				t.Fatalf("old pending call was evicted: %q", last.ContentText)
			}
			if len(e.errs) != 0 {
				t.Fatalf("completed calls reported as lost: %v", e.errs)
			}

			e.auth.origin = collector.OriginSymmetryRun
			records = records[:0]
			for i := range 257 {
				records = append(records, d.call(root, fmt.Sprint("open-", i)))
			}
			write(t, root, d.path, records...)
			e.sync()
			if !errors.Is(errors.Join(e.errs...), collector.ErrUnsupportedRecord) {
				t.Fatalf("overflow not reported: %v", e.errs)
			}
		})
	}
}
