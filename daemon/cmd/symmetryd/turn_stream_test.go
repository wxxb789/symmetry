package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const (
	streamRun  = "run-1"
	streamTurn = "turn-1"
	streamSHA  = "5ea1"
)

// newStreamBridge is the bridge for one command planned as a writer turn, with
// no process behind it.
func newStreamBridge(t testing.TB, argv []string, sink *workroomTimelineSink) *supervisedTurnBridge {
	t.Helper()
	launch, err := registry.Default().Plan(harness.LaunchRequest{Argv: argv, AccessMode: "writer"})
	if err != nil {
		t.Fatal(err)
	}
	boundary := egress.New(scrubber.NewRegistry())
	bridge, err := newSupervisedTurnBridge(streamRun, streamTurn, "room", "", launch, sink, &daemonRuntime{boundary: boundary}, boundary, nil)
	if err != nil {
		t.Fatal(err)
	}
	bridge.BindExpectedSeed(1, streamSHA)
	return bridge
}

type streamVerdict struct {
	consumed bool
	evidence string
	tools    []string
	session  string
	failed   bool
	output   string
}

func drainStream(t testing.TB, bridge *supervisedTurnBridge, lines []string) streamVerdict {
	t.Helper()
	if err := bridge.Drain(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n")); err != nil {
		t.Fatal(err)
	}
	var verdict streamVerdict
	select {
	case <-bridge.seedConsumedCh:
		verdict.consumed = true
	default:
	}
	tools, evidence := bridge.ObservedToolEvidence()
	verdict.evidence = evidence
	if tools != nil {
		verdict.tools = *tools
	}
	verdict.session = bridge.ObservedNativeSessionID()
	verdict.failed = bridge.IsStreamFailed()
	output, err := bridge.FinishOutput()
	if err != nil {
		t.Fatal(err)
	}
	verdict.output = strings.TrimSpace(string(output))
	return verdict
}

func (want streamVerdict) check(t *testing.T, got streamVerdict) {
	t.Helper()
	if got.consumed != want.consumed || got.evidence != want.evidence || !slices.Equal(got.tools, want.tools) ||
		got.session != want.session || got.failed != want.failed || got.output != want.output {
		t.Fatalf("verdict = %+v, want %+v", got, want)
	}
}

// A child that exits or is aborted before acknowledging must not hold the
// Writer Lock for the rest of the seed timeout.
func TestSeedWaitEndsWithTheChildOutputStream(t *testing.T) {
	t.Parallel()
	const thread, started = `{"type":"thread.started","thread_id":"t-1"}`, `{"type":"turn.started"}`
	wait := func(lines ...string) error {
		bridge := newStreamBridge(t, []string{"codex", "exec"}, nil)
		drainStream(t, bridge, lines)
		return bridge.WaitSeedConsumed(testContext(t), 10*time.Second)
	}
	if err := wait(thread); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("unacknowledged seed: error = %v, want the ended stream", err)
	}
	// Both signals are ready here; consumption must win every time.
	bridge := newStreamBridge(t, []string{"codex", "exec"}, nil)
	drainStream(t, bridge, []string{thread, started})
	for range 100 {
		if err := bridge.WaitSeedConsumed(testContext(t), 10*time.Second); err != nil {
			t.Fatalf("acknowledged seed: %v", err)
		}
	}
}

func TestCodexStreamProvesSeedToolsAndSessionOnlyForACompleteTurn(t *testing.T) {
	t.Parallel()
	const (
		thread    = `{"type":"thread.started","thread_id":"t-1"}`
		started   = `{"type":"turn.started"}`
		completed = `{"type":"turn.completed","usage":{}}`
	)
	observed := streamVerdict{consumed: true, evidence: "observed", session: "t-1"}
	unknown := streamVerdict{consumed: true, evidence: "unknown"}
	cases := map[string]struct {
		lines []string
		want  streamVerdict
	}{
		"complete turn":            {[]string{thread, started, completed}, observed},
		"session without a turn":   {[]string{thread}, streamVerdict{evidence: "unknown"}},
		"turn without a session":   {[]string{started, completed}, streamVerdict{evidence: "unknown"}},
		"completion without usage": {[]string{thread, started, `{"type":"turn.completed"}`}, unknown},
		"completion of another thread": {
			[]string{thread, started, `{"type":"turn.completed","thread_id":"t-2","usage":{}}`}, unknown},
		"failed turn": {[]string{thread, started, `{"type":"turn.failed"}`, completed},
			streamVerdict{consumed: true, evidence: "unknown", failed: true}},
		"command execution": {
			[]string{thread, started, `{"type":"item.completed","item":{"type":"command_execution"}}`, completed},
			streamVerdict{consumed: true, evidence: "observed", tools: []string{"bash"}, session: "t-1"}},
		// An MCP server can mutate anything, so a read-looking name is still an effect.
		"mcp call named read": {
			[]string{thread, started, `{"type":"item.completed","item":{"type":"mcp_tool_call","server":"files","tool":"read"}}`, completed},
			streamVerdict{consumed: true, evidence: "observed", tools: []string{"mcp:files/read"}, session: "t-1"}},
		"child-written tool frame": {
			[]string{thread, started, `{"symmetry_event":"tool_use","tool":"rm","mutating":true}`, completed}, observed},
		"private frames cannot stand in for the provider": {
			[]string{`{"symmetry_event":"seed_ack","run_id":"run-1","turn_id":"turn-1","seed_sha256":"5ea1"}`,
				`{"symmetry_event":"turn_stream_ready","run_id":"run-1","turn_id":"turn-1","seed_sha256":"5ea1"}`,
				`{"symmetry_event":"turn_complete"}`},
			streamVerdict{evidence: "unknown"}},
		"session id with a space": {
			[]string{`{"type":"thread.started","thread_id":"a b"}`, started, completed}, streamVerdict{evidence: "unknown"}},
		"overlong session id": {
			[]string{`{"type":"thread.started","thread_id":"` + strings.Repeat("a", 129) + `"}`, started, completed},
			streamVerdict{evidence: "unknown"}},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test.want.check(t, drainStream(t, newStreamBridge(t, []string{"codex", "exec"}, nil), test.lines))
		})
	}
}

func TestClaudeStreamProvesSeedToolsAndSessionOnlyForASuccessfulResult(t *testing.T) {
	t.Parallel()
	const (
		init    = `{"type":"system","subtype":"init","session_id":"c-1"}`
		success = `{"type":"result","subtype":"success","session_id":"c-1","result":"NO_REPLY"}`
		silent  = `{"type":"assistant","session_id":"c-1","message":{"content":[{"type":"text","text":"NO_REPLY"}]}}`
	)
	observed := streamVerdict{consumed: true, evidence: "observed", session: "c-1", output: "NO_REPLY"}
	refused := func(failed bool) streamVerdict {
		return streamVerdict{consumed: true, evidence: "unknown", failed: failed}
	}
	cases := map[string]struct {
		lines []string
		want  streamVerdict
	}{
		"reply repeated by the result is emitted once": {[]string{init, silent, success}, observed},
		"nested tool use": {
			[]string{init, `{"type":"assistant","session_id":"c-1","message":{"content":[{"type":"tool_use","name":"Edit"}]}}`, success},
			streamVerdict{consumed: true, evidence: "observed", tools: []string{"Edit"}, session: "c-1", output: "NO_REPLY"}},
		"no init": {[]string{silent, success}, streamVerdict{evidence: "unknown"}},
		"uncorrelated tool frame fails the stream": {
			[]string{init, `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit"}]}}`},
			refused(true)},
		"foreign session frames are ignored": {
			[]string{init, `{"type":"assistant","session_id":"c-2","message":{"content":[{"type":"tool_use","name":"Edit"},{"type":"text","text":"foreign"}]}}`, success},
			observed},
		"error result":       {[]string{init, `{"type":"result","subtype":"success","is_error":true,"session_id":"c-1"}`}, refused(true)},
		"non-success result": {[]string{init, `{"type":"result","subtype":"error_max_turns","session_id":"c-1"}`}, refused(true)},
		"result of another session": {
			[]string{init, `{"type":"result","subtype":"success","session_id":"c-2"}`}, refused(false)},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test.want.check(t, drainStream(t, newStreamBridge(t, []string{"claude"}, nil), test.lines))
		})
	}
}

// An untrusted binary gets the seed over stdin and proves nothing about tools.
func TestStdinRouteConsumesTheSeedOnlyOnAnExactAcknowledgement(t *testing.T) {
	t.Parallel()
	ack := func(run, turn, sha string) string {
		return `{"symmetry_event":"seed_ack","run_id":"` + run + `","turn_id":"` + turn + `","seed_sha256":"` + sha + `"}`
	}
	cases := map[string]struct {
		line     string
		consumed bool
	}{
		"exact":         {ack(streamRun, streamTurn, streamSHA), true},
		"other digest":  {ack(streamRun, streamTurn, "beef"), false},
		"other run":     {ack("run-2", streamTurn, streamSHA), false},
		"other turn":    {ack(streamRun, "turn-2", streamSHA), false},
		"unattributed":  {ack("", "", streamSHA), false},
		"provider-like": {`{"type":"turn.started"}`, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := drainStream(t, newStreamBridge(t, []string{"some-agent"}, nil), []string{test.line})
			if got.consumed != test.consumed || got.evidence != "unknown" || got.tools != nil || got.session != "" {
				t.Fatalf("verdict = %+v, want consumed=%v and unknown evidence", got, test.consumed)
			}
		})
	}
}
