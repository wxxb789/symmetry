package harness_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

// probeChild runs one real probe against a scripted child process.
func probeChild(t *testing.T, script childproc.Script, timeout time.Duration, maxBytes int) (harness.ProbeOutput, error) {
	t.Helper()
	argv := childproc.Argv(t, script)
	return harness.RunProbe(context.Background(), harness.ProbeSpec{
		Executable: argv[0],
		Args:       argv[1:],
		// A race-built child otherwise sleeps one second before exiting.
		Env:      append(harness.MinimalEnv(os.Environ()), "GORACE=atexit_sleep_ms=0"),
		Timeout:  timeout,
		MaxBytes: maxBytes,
	})
}

func TestProbeCapsStdoutAndStderrTogether(t *testing.T) {
	t.Parallel()
	block := strings.Repeat("y", 4<<10)
	tests := []struct {
		name      string
		script    childproc.Script
		maxBytes  int
		captured  int
		truncated bool
	}{
		{"within budget", childproc.Script{Stdout: "out", Stderr: "err"}, 1 << 10, 6, false},
		{"one budget for both streams", childproc.Script{Stdout: block, Stderr: block}, 1 << 10, 1 << 10, true},
		{"request above the ceiling", childproc.Script{Fill: 128 << 10}, 256 << 10, harness.MaxOutputBytes, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			output, err := probeChild(t, test.script, harness.MaxProbeTimeout, test.maxBytes)
			if err != nil {
				t.Fatal(err)
			}
			captured := len(output.Stdout) + len(output.Stderr)
			if captured != test.captured || output.Truncated != test.truncated {
				t.Fatalf("captured %d truncated=%t, want %d truncated=%t", captured, output.Truncated, test.captured, test.truncated)
			}
		})
	}
}

func TestProbeTreatsAnyExitCodeAsOutput(t *testing.T) {
	t.Parallel()
	for name, code := range map[string]int{"success": 0, "failure": 3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			output, err := probeChild(t, childproc.Script{Stdout: "cli 1.2.3\n", Stderr: "warning\n", Exit: code}, harness.MaxProbeTimeout, 0)
			if err != nil {
				t.Fatal(err)
			}
			if output.ExitCode != code || output.TimedOut || output.Truncated ||
				string(output.Stdout) != "cli 1.2.3\n" || string(output.Stderr) != "warning\n" {
				t.Fatalf("output = %+v", output)
			}
		})
	}
}

func TestProbeDeadlineBoundsAHangingCLI(t *testing.T) {
	t.Parallel()
	for name, budget := range map[string]time.Duration{"normal budget": 200 * time.Millisecond, "very short budget": 10 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			started := time.Now()
			output, err := probeChild(t, childproc.Script{Hang: true}, budget, 0)
			elapsed := time.Since(started)
			// A budget shorter than process creation cannot prove containment.
			if err != nil && !errors.Is(err, harness.ErrContainmentUnproven) {
				t.Fatal(err)
			}
			// The bound is loose for loaded hosts and far below the child's hang.
			if !output.TimedOut || elapsed > budget+3*time.Second {
				t.Fatalf("timed out=%t after %s with budget %s", output.TimedOut, elapsed, budget)
			}
		})
	}
}

func TestProbeIsNotStalledByADescendantHoldingThePipes(t *testing.T) {
	t.Parallel()
	output, err := probeChild(t, childproc.Script{
		Grandchild: &childproc.Script{Hang: true},
		Stdout:     "cli 1.2.3\n",
	}, harness.MaxProbeTimeout, 0)
	if err != nil {
		t.Fatal(err)
	}
	if output.TimedOut || output.ExitCode != 0 || !strings.Contains(string(output.Stdout), "cli 1.2.3\n") {
		t.Fatalf("output = %+v, stdout = %q", output, output.Stdout)
	}
}

func TestProbeRejectsUnboundedOrUnrunnableSpecs(t *testing.T) {
	t.Parallel()
	absent := filepath.Join(t.TempDir(), "absent-cli")
	for name, spec := range map[string]harness.ProbeSpec{
		"timeout above the bound": {Executable: childproc.Argv(t, childproc.Script{})[0], Timeout: harness.MaxProbeTimeout + time.Millisecond},
		"empty executable":        {},
		"missing executable":      {Executable: absent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := harness.RunProbe(context.Background(), spec); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// installEmpty puts a file that PATH lookup accepts as an executable into dir.
// Lookup and launch planning never run it.
func installEmpty(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFindExecutableResolvesOnlyFiles(t *testing.T) {
	t.Parallel()
	dirs, files := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "claude.exe"} {
		if err := os.Mkdir(filepath.Join(dirs, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	want := installEmpty(t, files, "claude")

	if path, ok := harness.FindExecutable("claude", []string{dirs}); ok {
		t.Errorf("directory resolved to %q", path)
	}
	if path, ok := harness.FindExecutable("absent-cli", []string{files}); ok {
		t.Errorf("absent name resolved to %q", path)
	}
	if path, ok := harness.FindExecutable("claude", []string{dirs, files}); !ok || !strings.EqualFold(path, want) {
		t.Errorf("resolved %q, %t, want %q", path, ok, want)
	}
}

func TestMinimalEnvKeepsOnlyStartUpVariables(t *testing.T) {
	t.Parallel()
	got := harness.MinimalEnv([]string{
		"PATH=/usr/bin",
		"HOME=/home/member",
		"ANTHROPIC_API_KEY=sk",
		"AWS_SECRET_ACCESS_KEY=aws",
		"GH_TOKEN=gh",
		"LD_PRELOAD=/evil.so",
		"NODE_OPTIONS=--require /evil.js",
		"malformed",
	})
	if want := []string{"HOME=/home/member", "PATH=/usr/bin"}; !slices.Equal(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}
}
