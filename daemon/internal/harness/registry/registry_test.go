package registry_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/registry"
)

func TestDefaultRegistryDeclaresEveryHarness(t *testing.T) {
	t.Parallel()
	const native, next, none = harness.SteerNativeMidTurn, harness.SteerNextTurn, harness.SteerUnsupported
	const sandbox, flag = harness.ReadonlyOSSandbox, harness.ReadonlyToolFlag
	tests := []struct {
		kind        harness.Kind
		binary, ccc string
		steer       harness.SteerMode
		readonly    harness.ReadonlyLevel
		resume      bool
	}{
		{harness.ClaudeCode, "claude", "claude", next, flag, true},
		{harness.Codex, "codex", "codex", native, sandbox, true},
		{harness.Omp, "omp", "omp", native, flag, true},
		{harness.Pi, "pi", "pi", next, flag, true},
		{harness.Omo, "omo", "", next, flag, true},
		{harness.Opencode, "opencode", "opencode", next, flag, true},
		{harness.Dsh, "dsh", "dsh", none, flag, false},
		{harness.Antigravity, "agy", "", next, flag, true},
		{harness.Copilot, "copilot", "", next, flag, true},
	}
	reports, err := registry.Default().Discover(context.Background(), harness.Options{
		Lookup: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != len(tests) {
		t.Fatalf("discovery reports %d kinds, want %d", len(reports), len(tests))
	}
	for _, test := range tests {
		adapter, ok := registry.Default().Adapter(test.kind)
		if !ok {
			t.Errorf("%s: not registered", test.kind)
			continue
		}
		spec := adapter.Describe()
		declared := spec.Declared
		if spec.Binary != test.binary || spec.CccName != test.ccc || declared.SteerMode != test.steer ||
			declared.ReadonlyEnforcement != test.readonly || declared.Resume != test.resume {
			t.Errorf("%s: spec = %+v", test.kind, spec)
		}
		if err := declared.Validate(); err != nil {
			t.Errorf("%s: %v", test.kind, err)
		}
	}
}

func TestByExecutableResolvesOnlyBinaryNames(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]harness.Kind{
		"claude":                                 harness.ClaudeCode,
		"claude.exe":                             harness.ClaudeCode,
		"CLAUDE.CMD":                             harness.ClaudeCode,
		"codex.bat":                              harness.Codex,
		"omp.sh":                                 harness.Omp,
		filepath.Join("opt", "bin", "agy"):       harness.Antigravity,
		filepath.Join("tools", "Copilot.EXE"):    harness.Copilot,
		"claude-code":                            "",
		"claude_code":                            "",
		"antigravity":                            "",
		"codex.ps1":                              "",
		filepath.Join("codex", "something-else"): "",
		"":                                       "",
	} {
		var got harness.Kind
		if adapter, ok := registry.Default().ByExecutable(name); ok {
			got = adapter.Describe().HarnessKind
		}
		if got != want {
			t.Errorf("ByExecutable(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestNewRejectsAmbiguousAdapterTables(t *testing.T) {
	t.Parallel()
	codex := harness.Spec{HarnessKind: harness.Codex, Binary: "codex"}
	for name, adapters := range map[string][]harness.Adapter{
		"duplicate kind":   {codex, harness.Spec{HarnessKind: harness.Codex, Binary: "other"}},
		"duplicate binary": {codex, harness.Spec{HarnessKind: harness.Pi, Binary: "CODEX.exe"}},
		"nil adapter":      {codex, nil},
	} {
		if _, err := registry.New(adapters...); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
