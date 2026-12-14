package harness

import "testing"

// testAdapters is the in-package descriptor table discovery tests exercise.
// Production adapters live under internal/harness/adapters and are registered
// by internal/harness/registry.
func testAdapters() []Adapter {
	base := Capabilities{
		StreamEvents:        true,
		Cancel:              true,
		SteerMode:           SteerNextTurn,
		Resume:              true,
		ReadonlyEnforcement: ReadonlyToolFlag,
		UsageReporting:      UsageUnknown,
	}
	withSteer := func(mode SteerMode) Capabilities {
		caps := base
		caps.SteerMode = mode
		return caps
	}
	codex := base
	codex.SteerMode = SteerNativeMidTurn
	codex.ReadonlyEnforcement = ReadonlyOSSandbox
	omp := withSteer(SteerNativeMidTurn)
	dsh := withSteer(SteerUnsupported)
	dsh.Resume = false
	return []Adapter{
		testAdapter{Spec{HarnessKind: ClaudeCode, Binary: "claude", AliasNames: []string{"claude-code", "claude_code"}, Declared: base, CccName: "claude"}},
		testAdapter{Spec{HarnessKind: Codex, Binary: "codex", Declared: codex, CccName: "codex"}},
		testAdapter{Spec{HarnessKind: Omp, Binary: "omp", Declared: omp, CccName: "omp"}},
		testAdapter{Spec{HarnessKind: Pi, Binary: "pi", Declared: base, CccName: "pi"}},
		testAdapter{Spec{HarnessKind: Omo, Binary: "omo", Declared: base}},
		testAdapter{Spec{HarnessKind: Opencode, Binary: "opencode", ListArgs: []string{"models"}, Declared: base, CccName: "opencode"}},
		testAdapter{Spec{HarnessKind: Dsh, Binary: "dsh", Declared: dsh, CccName: "dsh"}},
		testAdapter{Spec{HarnessKind: Antigravity, Binary: "agy", Declared: base}},
		testAdapter{Spec{HarnessKind: Copilot, Binary: "copilot", Declared: base}},
	}
}

type testAdapter struct{ Spec }

func testAdapterFor(kind Kind) (Adapter, bool) {
	for _, adapter := range testAdapters() {
		if adapter.Kind() == kind {
			return adapter, true
		}
	}
	return nil, false
}

func testBinary(kind Kind) string {
	adapter, ok := testAdapterFor(kind)
	if !ok {
		return ""
	}
	return adapter.Executable()
}

func mustAdapter(t *testing.T, kind Kind) Adapter {
	t.Helper()
	adapter, ok := testAdapterFor(kind)
	if !ok {
		t.Fatalf("missing test adapter for %s", kind)
	}
	return adapter
}
