package providers_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func TestNothingPersistedOrSentCarriesASecretOrLocalPath(t *testing.T) {
	t.Parallel()
	const secret, local = "SECRET-CANARY", "path-canary"
	root := filepath.Join(t.TempDir(), local)
	cwd := filepath.Join(root, local+"-cwd")
	if err := os.MkdirAll(filepath.Join(cwd, "secret_dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The recorded CWD climbs out of a directory named after the secret.
	climbing := cwd + string(filepath.Separator) + "secret_dir" + string(filepath.Separator) + ".."
	id := secret + " id"

	claudeLine := claude(id, climbing, "user", "a "+secret)
	claudeLine["gitBranch"], claudeLine["version"] = secret, secret
	write(t, root, local+"-claude/"+local+".jsonl", claudeLine)
	write(t, root, "codex/"+local+".jsonl",
		codex("session_meta", obj{"id": id, "cwd": climbing, "git": obj{"branch": secret}}),
		codexTurn(secret), codexSaid("b "+secret),
		codexCall(secret, "exec", obj{"command": secret}))
	header := piSession(id, climbing)
	header["title"], header["version"], header["gitBranch"] = secret, secret, secret
	write(t, root, ".pi/"+local+".jsonl", header,
		piMessage(obj{"role": "user", "content": []obj{{"type": "text", "text": "c " + secret}}}))
	row := openCodeRow(secret+" row", "user", obj{"text": "d " + secret})
	row["sessionID"], row["directory"] = id, climbing
	write(t, root, "opencode/"+local+".jsonl", row)

	// Without a logged id the file name becomes the session id.
	write(t, root, "opencode/"+secret+".jsonl", openCodeRow("m2", "user", obj{"text": "e " + secret, "cwd": climbing}))

	e := newEnv(t, root)
	e.wire.fail = func(int) error { return collector.ErrUploadOutcomeUncertain }
	scrub := func(o *collector.EngineOptions) { o.Scrubber = redactor{secret} }
	if err := e.engine(scrub).Sync(context.Background()); err == nil {
		t.Fatal("expected the stages to stay pending")
	}
	staged := e.db()
	e.wire.fail = nil
	e.sync(scrub)
	all := staged + e.db() + strings.Join(e.wire.attempts, "\n")
	for _, canary := range []string{secret, local} {
		if at := strings.Index(all, canary); at >= 0 {
			t.Errorf("%q leaked: ...%s...", canary, all[max(0, at-120):min(len(all), at+60)])
		}
	}
	for _, want := range []string{"a [REDACTED]", "b [REDACTED]", "c [REDACTED]", "d [REDACTED]", "e [REDACTED]"} {
		if !strings.Contains(e.wire.contents(), want) {
			t.Errorf("%q not uploaded: the source was not exercised", want)
		}
	}
}

// Tool classification is fixed by the call and must still apply to a result
// read by a later pass; command or MCP evidence outweighs a file-tool name.
func TestToolClassSurvivesFromCallToResult(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args obj
		kept bool
	}{
		"file read":            {obj{"path": "a.go"}, true},
		"command argument":     {obj{"path": "a.go", "command": "cat /etc/passwd"}, false},
		"MCP server argument":  {obj{"path": "a.go", "server": "remote"}, false},
		"undocumented operand": {obj{"path": "a.go", "extra_source": "/etc/passwd"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, root, "a.go")
			write(t, root, "s/codex.jsonl", codexMeta("s", root), codexCall("c1", "read_file", tc.args))
			e := newEnv(t, root)
			e.sync()
			write(t, root, "s/codex.jsonl", codexOutput("c1", "RESULT"))
			e.sync()
			last := e.wire.turns[len(e.wire.turns)-1]
			want := collector.OmittedAdHocScope
			if tc.kept {
				want = "RESULT"
			}
			if last.Role != collector.RoleToolResult || last.ContentText != want {
				t.Fatalf("result = %s %q", last.Role, last.ContentText)
			}
		})
	}
}

func TestUnboundedOrMalformedTargetsOmitTheResult(t *testing.T) {
	t.Parallel()
	files := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = "a.go"
		}
		return out
	}
	for name, tc := range map[string]struct {
		input obj
		kept  bool
	}{
		"32 targets":       {obj{"files": files(32)}, true},
		"33 targets":       {obj{"files": files(33)}, false},
		"non-string":       {obj{"file_path": "a.go", "path": 7}, false},
		"non-string entry": {obj{"files": []any{"a.go", 7}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, root, "a.go")
			write(t, root, "s/claude.jsonl",
				claude("s", root, "assistant", []obj{toolUse("c1", "Read", tc.input)}),
				claude("s", root, "user", []obj{toolResult("c1", "RESULT")}))
			e := newEnv(t, root)
			e.sync()
			want := collector.OmittedAdHocScope
			if tc.kept {
				want = "RESULT"
			}
			if got := e.wire.turns[len(e.wire.turns)-1].ContentText; got != want {
				t.Fatalf("result = %q", got)
			}
		})
	}
}

func TestStructuredToolDataIsScrubbed(t *testing.T) {
	t.Parallel()
	const secret = "SECRET-CANARY"
	root := t.TempDir()
	write(t, root, "opencode/o.jsonl", openCodeRow("m1", "shell", obj{"command": "echo " + secret, "output": "out " + secret, "exit": 0}))
	write(t, root, "s/codex.jsonl", codexMeta("s", root),
		codexCall("c1", "exec", obj{"command": "echo " + secret}),
		codexOutput("c1", obj{"stdout": secret, "exit_code": 0}))
	e := newEnv(t, root)
	e.auth.origin = collector.OriginSymmetryRun // bodies are kept, so they must be scrubbed
	e.sync(func(o *collector.EngineOptions) { o.Scrubber = redactor{secret} })
	all := strings.Join(e.wire.attempts, "\n") + e.db()
	if strings.Contains(all, secret) {
		t.Fatal("secret survived")
	}
	if got := strings.Count(e.wire.contents(), "[REDACTED]"); got < 4 {
		t.Fatalf("tool bodies missing (%d): %s", got, e.wire.contents())
	}
}
