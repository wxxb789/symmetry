package copilot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

const fakeVersion = "GitHub Copilot CLI 1.0.125."

const fakeHelp = `Usage: copilot [OPTIONS] [COMMAND]

Options:
      --acp
          Start as Agent Client Protocol server
      --additional-mcp-config <json>
          Additional MCP servers configuration as JSON string or file
      --allow-tool [<tools>...]
          Tools the CLI has permission to use
      --deny-tool [<tools>...]
          Deny a specific tool
      --no-auto-update
          Disable downloading CLI updates automatically
      --output-format <format>
          Output format: 'text' (default) or 'json'
  -p, --prompt <text>
          Execute a prompt in non-interactive mode
  -r, --resume [<value>]
          Resume from a previous session
`

func TestMain(m *testing.M) {
	if os.Getenv("COPILOT_FAKE_CLI") == "1" {
		os.Exit(runFakeCLI(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeCLI is a local helper-process double for `copilot`; it never contacts
// a provider and never reads a credential.
func runFakeCLI(args []string) int {
	if len(args) == 0 {
		return 2
	}
	switch args[0] {
	case "--version":
		fmt.Print(fakeVersion + "\n")
		return 0
	case "--help":
		fmt.Print(fakeHelp)
		return 0
	case "--acp":
		fmt.Println(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"0c0a0000-0000-4000-8000-000000000051","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"fake-acp"}}}}`)
		return 0
	default:
		return 2
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fixtureLines(t *testing.T, name string) []string {
	t.Helper()
	raw := strings.TrimRight(string(fixture(t, name)), "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func writeSession(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendSession(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func discoverOne(t *testing.T, root string) collector.SourceRef {
	t.Helper()
	refs, err := Collector().Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("discovered %d refs, want 1", len(refs))
	}
	return refs[0]
}

func parseProvider(t *testing.T, ref collector.SourceRef, cursor collector.SourceCursor) collector.ParseDelta {
	t.Helper()
	delta, err := Collector().ParseIncremental(context.Background(), ref, cursor, nil)
	if err != nil {
		t.Fatal(err)
	}
	return delta
}

func advanceCursor(ref collector.SourceRef, cursor collector.SourceCursor, delta collector.ParseDelta) collector.SourceCursor {
	last := len(delta.Turns)
	if delta.IncarnationSeq == cursor.IncarnationSeq {
		last += cursor.LastTurnSeq
	}
	return collector.SourceCursor{
		SourceID: ref.SourceID,
		IncarnationState: collector.IncarnationState{
			FileID:          delta.FileID,
			IncarnationSeq:  delta.IncarnationSeq,
			CommittedOffset: delta.NextOffset,
			PrefixSHA256:    delta.PrefixSHA256,
			TailSHA256:      delta.TailSHA256,
			LastTurnSeq:     last,
			Continuation:    delta.Continuation,
			Deferred:        delta.Deferred,
		},
		RowDigests: delta.RowDigests,
		Session:    delta.Session,
	}
}

func testRef(path, sessionID string) collector.SourceRef {
	return collector.SourceRef{
		Kind:            collectorKind,
		SourceID:        "test:" + path,
		Path:            path,
		NativeSessionID: sessionID,
		CWD:             "/work/project",
		GitBranch:       "main",
		Binding:         collector.Binding{Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry"},
	}
}

func decodeLines(t *testing.T, ref collector.SourceRef, cursor collector.SourceCursor, lines []string, isolated bool) (*session, []collector.DecodeStep) {
	t.Helper()
	decoded := newSession(ref, cursor, false)
	steps := make([]collector.DecodeStep, 0, len(lines))
	for _, line := range lines {
		step, err := decoded.Decode(collector.Record{Line: []byte(line)}, collector.DecodeRecordContext{IsolatedOversized: isolated})
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, step)
	}
	return decoded, steps
}

func jsonObjects(t *testing.T, lines []string) []map[string]any {
	t.Helper()
	objects := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var object map[string]any
		if err := json.Unmarshal([]byte(line), &object); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, object)
	}
	return objects
}

func probeConfig(t *testing.T, version, help string) harness.ProbeConfig {
	t.Helper()
	return harness.ProbeConfig{
		Lookup: func(string) (string, bool) { return "copilot", true },
		Probe: func(_ context.Context, spec harness.ProbeSpec) (harness.ProbeOutput, error) {
			switch spec.Args[0] {
			case "--version":
				return harness.ProbeOutput{Stdout: []byte(version), ExitCode: 0}, nil
			case "--help":
				return harness.ProbeOutput{Stdout: []byte(help), ExitCode: 0}, nil
			default:
				return harness.ProbeOutput{ExitCode: 2}, nil
			}
		},
		Dir:      t.TempDir(),
		Env:      []string{"HOME=" + t.TempDir()},
		Timeout:  3 * time.Second,
		MaxBytes: 1 << 20,
	}
}

func requireProbeError(t *testing.T, report harness.ProbeReport, code, detail string) {
	t.Helper()
	for _, probeErr := range report.ProbeErrors {
		if probeErr.Code == code && (detail == "" || probeErr.Detail == detail) {
			return
		}
	}
	t.Fatalf("missing probe error %q/%q in %+v", code, detail, report.ProbeErrors)
}
