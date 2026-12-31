package agentswitch

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type fakeCCC struct {
	missing bool
	output  string
	runErr  error
	args    []string
	dir     string
}

func (f *fakeCCC) LookPath(string) (string, error) {
	if f.missing {
		return "", errors.New("not on PATH")
	}
	return "ccc", nil
}

func (f *fakeCCC) Run(_ context.Context, dir, _ string, args []string) ([]byte, error) {
	f.dir, f.args = dir, args
	return []byte(f.output), f.runErr
}

const stockReport = `{"conversion":{"state":"converted","losses":{"reasoning_text":4}},
"installation":{"state":"installed"},"verification":{"load":{"state":"verified"}},
"target_session":{"session_id":"seeded-1"}}`

func TestCCCReportMapsEvidenceOnly(t *testing.T) {
	t.Parallel()
	processErr := errors.New("ccc exited with status 3")
	proven := Conversion{Converted: true, Installed: true, Loaded: true, SeededTargetSession: "seeded-1"}
	unloaded := Conversion{Converted: true, Installed: true, SeededTargetSession: "seeded-1"}
	tests := []struct {
		name    string
		output  string
		runErr  error
		want    Conversion
		wantErr bool
	}{
		{name: "nested stock report, upstream loss categories not relabelled", output: stockReport, want: proven},
		{name: "flat report keeps its losses", output: `{"converted":true,"installed":true,"loaded":true,"seeded_target_session_id":"seeded-1","losses":{"role_flattened":2}}`,
			want: Conversion{Converted: true, Installed: true, Loaded: true, SeededTargetSession: "seeded-1", Losses: Losses{RoleFlattened: 2}}},
		{name: "exit zero without verified load", output: `{"conversion":{"state":"converted"},"installation":{"state":"installed"},"verification":{"load":{"state":"failed"}},"target_session":{"session_id":"seeded-1"}}`, want: unloaded},
		{name: "late process error keeps partial evidence", output: `{"conversion":{"state":"converted"},"installation":{"state":"installed"},"target_session":{"session_id":"seeded-1"}}`, runErr: processErr, want: unloaded, wantErr: true},
		{name: "invalid output keeps the process error", output: "panic: boom", runErr: processErr, wantErr: true},
		{name: "missing target session keeps partial flags", output: `{"conversion":{"state":"converted"},"installation":{"state":"installed"}}`,
			want: Conversion{Converted: true, Installed: true}, wantErr: true},
		{name: "incomplete flat report", output: `{"converted":true,"installed":true}`, wantErr: true},
		{name: "flat report without a session", output: `{"converted":true,"installed":true,"loaded":true}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			client := &Client{Runner: &fakeCCC{output: test.output, runErr: test.runErr}, Binary: "ccc"}
			got, err := client.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "s"}, "codex", "staging")
			if got != test.want {
				t.Fatalf("conversion = %+v, want %+v", got, test.want)
			}
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, want error %v", err, test.wantErr)
			}
			if test.runErr != nil && !errors.Is(err, test.runErr) {
				t.Fatalf("error = %v, want the process error", err)
			}
		})
	}
}

func TestCCCInvocation(t *testing.T) {
	t.Parallel()
	runner := &fakeCCC{output: stockReport}
	client := &Client{Runner: runner, Binary: "ccc"}
	dir := t.TempDir()
	if _, err := client.Continue(context.Background(), dir, Source{Provider: "claude_code", ID: "sess-9"}, "codex", "staging-home"); err != nil {
		t.Fatal(err)
	}
	want := []string{"continue", "claude:sess-9", "--to", "codex", "--target-home", "staging-home", "--verify", "load", "--json"}
	if !slices.Equal(runner.args, want) || runner.dir != dir {
		t.Fatalf("ccc ran %q in %q, want %q in %q", runner.args, runner.dir, want, dir)
	}
}

func TestCCCRefusals(t *testing.T) {
	t.Parallel()
	source := Source{Provider: "claude_code", ID: "s"}
	tests := []struct {
		name    string
		runner  fakeCCC
		source  Source
		target  string
		wantErr error
		ran     bool
	}{
		{name: "missing binary", runner: fakeCCC{missing: true}, source: source, target: "codex", wantErr: ErrCCCMissing},
		{name: "structured no-dialogue state", runner: fakeCCC{output: `{"state":"no-transferable-conversation"}`}, source: source, target: "codex", wantErr: ErrNoTransferableConversation, ran: true},
		{name: "structured no-dialogue error with exit status", runner: fakeCCC{output: `{"error":"no_transferable_conversation"}`, runErr: errors.New("exit 1")}, source: source, target: "codex", wantErr: ErrNoTransferableConversation, ran: true},
		{name: "no source session", source: Source{Provider: "claude_code"}, target: "codex", wantErr: ErrNoTransferableConversation},
		{name: "source kind without ccc", source: Source{Provider: "claude", ID: "s"}, target: "codex", wantErr: ErrNoTransferableConversation},
		{name: "target that is not a ccc target", source: source, target: "claude"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runner := test.runner
			_, err := (&Client{Runner: &runner, Binary: "ccc"}).Continue(context.Background(), t.TempDir(), test.source, test.target, "staging")
			if err == nil || (test.wantErr != nil && !errors.Is(err, test.wantErr)) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if ran := runner.args != nil; ran != test.ran {
				t.Fatalf("ccc ran = %v, want %v", ran, test.ran)
			}
		})
	}
}

func TestCCCAcceptsOnlyCanonicalHarnessKinds(t *testing.T) {
	t.Parallel()
	client := &Client{Runner: &fakeCCC{}, Binary: "ccc"}
	for kind, want := range map[string]bool{"claude_code": true, "codex": true, "claude": false, "unknown": false, "": false} {
		if got := client.Available(kind); got != want {
			t.Errorf("Available(%q) = %v, want %v", kind, got, want)
		}
		if got := client.SupportsPair(kind, "codex"); got != want {
			t.Errorf("SupportsPair(%q, codex) = %v, want %v", kind, got, want)
		}
		if got := client.SupportsPair("codex", kind); got != want {
			t.Errorf("SupportsPair(codex, %q) = %v, want %v", kind, got, want)
		}
	}
}
