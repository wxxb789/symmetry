package registry

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

func TestDefaultRegistryCoversEveryExistingHarness(t *testing.T) {
	want := map[harness.Kind]string{
		harness.ClaudeCode:  "claude",
		harness.Codex:       "codex",
		harness.Omp:         "omp",
		harness.Pi:          "pi",
		harness.Omo:         "omo",
		harness.Opencode:    "opencode",
		harness.Dsh:         "dsh",
		harness.Antigravity: "agy",
		harness.Copilot:     "copilot",
	}
	registry := Default()
	if got := registry.Kinds(); len(got) != len(want) {
		t.Fatalf("discoverable kinds = %v, want %d", got, len(want))
	}
	for kind, executable := range want {
		adapter, ok := registry.Adapter(kind)
		if !ok {
			t.Fatalf("missing adapter for %s", kind)
		}
		if adapter.Executable() != executable {
			t.Fatalf("%s executable = %q, want %q", kind, adapter.Executable(), executable)
		}
		if err := adapter.DeclaredCapabilities().Validate(); err != nil {
			t.Fatalf("%s declared capabilities invalid: %v", kind, err)
		}
	}
}

func TestAliasesResolveToCanonicalKinds(t *testing.T) {
	registry := Default()
	cases := map[string]harness.Kind{
		"claude":       harness.ClaudeCode,
		"claude-code":  harness.ClaudeCode,
		"claude_code":  harness.ClaudeCode,
		"CLAUDE.CMD":   harness.ClaudeCode,
		"codex.exe":    harness.Codex,
		"agy":          harness.Antigravity,
		"opencode":     harness.Opencode,
		"/usr/bin/omp": harness.Omp,
	}
	for name, want := range cases {
		adapter, ok := registry.ByExecutable(name)
		if !ok {
			t.Fatalf("%q did not resolve", name)
		}
		if adapter.Kind() != want {
			t.Fatalf("%q resolved to %q, want %q", name, adapter.Kind(), want)
		}
	}
	if _, ok := registry.ByExecutable("not-a-harness"); ok {
		t.Fatal("unknown executable resolved")
	}
	for _, kind := range registry.Kinds() {
		if kind == "claude" {
			t.Fatal("claude alias leaked into canonical kinds")
		}
	}
}

func TestCopilotIsActiveAndHonest(t *testing.T) {
	registry := Default()
	adapter, ok := registry.ByExecutable("copilot")
	if !ok {
		t.Fatal("copilot must be registered")
	}
	if adapter.Kind() != harness.Copilot {
		t.Fatalf("copilot kind = %q", adapter.Kind())
	}
	if !adapter.Discoverable() {
		t.Fatal("copilot must be discoverable after Goal 0031")
	}
	found := false
	for _, kind := range registry.Kinds() {
		if kind == harness.Copilot {
			found = true
		}
	}
	if !found {
		t.Fatal("copilot missing from discovery")
	}
	if err := adapter.DispatchReady(); err != nil {
		t.Fatalf("copilot dispatch ready = %v", err)
	}
	transport, err := adapter.Stdio()
	if err != nil {
		t.Fatalf("copilot stdio = %v", err)
	}
	if transport.Executable != "copilot" || !transport.StdinPipe || !strings.Contains(strings.Join(transport.Args, " "), "--acp") {
		t.Fatalf("copilot transport = %+v", transport)
	}
	if adapter.DeclaredCapabilities().SteerMode == harness.SteerNativeMidTurn {
		t.Fatal("copilot must not claim native_mid_turn without a turn-bound ACP receipt")
	}
}

func TestCccTargetsAreAdapterOwned(t *testing.T) {
	registry := Default()
	want := map[harness.Kind]string{
		harness.ClaudeCode: "claude",
		harness.Codex:      "codex",
		harness.Omp:        "omp",
		harness.Pi:         "pi",
		harness.Opencode:   "opencode",
		harness.Dsh:        "dsh",
	}
	for _, kind := range registry.Kinds() {
		adapter, _ := registry.Adapter(kind)
		target, ok := adapter.CccTarget()
		expected, wanted := want[kind]
		if ok != wanted {
			t.Fatalf("%s ccc target presence = %v, want %v", kind, ok, wanted)
		}
		if ok && target != expected {
			t.Fatalf("%s ccc target = %q, want %q", kind, target, expected)
		}
	}
}

func TestSeededInvocationIsAdapterOwned(t *testing.T) {
	registry := Default()
	for _, kind := range []harness.Kind{harness.Codex, harness.ClaudeCode, harness.Copilot} {
		adapter, _ := registry.Adapter(kind)
		invocation, err := adapter.Invocation(harness.InvocationRequest{
			AccessMode: "writer",
			SeedFile:   "/tmp/seed.json",
			Seed:       []byte(`{"seed":true}`),
		})
		if err != nil {
			t.Fatalf("%s invocation: %v", kind, err)
		}
		if !invocation.SeedBound || len(invocation.Args) == 0 {
			t.Fatalf("%s invocation = %+v", kind, invocation)
		}
	}
	for _, kind := range []harness.Kind{harness.Pi, harness.Omp, harness.Omo, harness.Opencode, harness.Dsh, harness.Antigravity} {
		adapter, _ := registry.Adapter(kind)
		_, err := adapter.Invocation(harness.InvocationRequest{SeedFile: "/tmp/seed.json", Seed: []byte(`{}`)})
		if !errors.Is(err, harness.ErrSeedUnverified) {
			t.Fatalf("%s invocation error = %v, want ErrSeedUnverified", kind, err)
		}
	}
}

func TestDiscoverProjectsOnlyHonestCapabilities(t *testing.T) {
	reports, err := Default().Discover(context.Background(), harness.Options{
		Timeout: time.Second,
		Lookup:  func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(reports) != 9 {
		t.Fatalf("reports = %d, want 9", len(reports))
	}
	seen := map[harness.Kind]bool{}
	for _, report := range reports {
		seen[report.Kind] = true
		if report.Installed {
			t.Fatalf("%s reported installed with an empty lookup", report.Kind)
		}
		if report.Capabilities.Start || report.Capabilities.StreamEvents || report.Capabilities.Cancel {
			t.Fatalf("%s projected execution guarantees without a probe: %+v", report.Kind, report.Capabilities)
		}
		if report.Capabilities.LocalCccTarget {
			t.Fatalf("%s projected a ccc target without probe evidence", report.Kind)
		}
	}
	for kind := range map[harness.Kind]bool{
		harness.ClaudeCode: true, harness.Codex: true, harness.Omp: true, harness.Pi: true,
		harness.Omo: true, harness.Opencode: true, harness.Dsh: true, harness.Antigravity: true,
		harness.Copilot: true,
	} {
		if !seen[kind] {
			t.Fatalf("missing report for %s", kind)
		}
	}
}

func TestNewRejectsDuplicateKindsAndAliasCollisions(t *testing.T) {
	codex, _ := Default().Adapter(harness.Codex)
	if _, err := New(codex, codex); err == nil {
		t.Fatal("duplicate kind accepted")
	}
	first := harness.Spec{HarnessKind: harness.Codex, Binary: "codex"}
	second := harness.Spec{HarnessKind: harness.Pi, Binary: "pi", AliasNames: []string{"codex"}}
	if _, err := New(first, second); err == nil {
		t.Fatal("alias collision accepted")
	}
}

func TestStdioTransportIsAdapterOwned(t *testing.T) {
	registry := Default()
	for _, kind := range registry.Kinds() {
		adapter, _ := registry.Adapter(kind)
		config, err := adapter.Stdio()
		if err != nil {
			t.Fatalf("%s stdio: %v", kind, err)
		}
		if strings.TrimSpace(config.Executable) == "" {
			t.Fatalf("%s stdio executable missing", kind)
		}
		if config.Executable != adapter.Executable() {
			t.Fatalf("%s stdio executable = %q, adapter = %q", kind, config.Executable, adapter.Executable())
		}
	}
}
