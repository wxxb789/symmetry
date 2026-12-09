package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const probeHelperEnv = "HARNESS_PROBE_HELPER"

func TestProbeHelperProcess(t *testing.T) {
	mode := os.Getenv(probeHelperEnv)
	if mode == "" {
		return
	}

	switch mode {
	case "version":
		_, _ = os.Stdout.WriteString("codex-cli 0.52.1\n")
	case "sleep":
		time.Sleep(30 * time.Second)
	case "oversize":
		chunk := make([]byte, 4096)
		for i := range chunk {
			chunk[i] = 'x'
		}
		for range 64 {
			_, _ = os.Stdout.Write(chunk)
		}
	case "stderr-exit":
		_, _ = os.Stderr.WriteString("probe failed\n")
		os.Exit(3)
	case "both-streams":
		chunk := strings.Repeat("y", 1024)
		for range 32 {
			_, _ = os.Stdout.WriteString(chunk)
			_, _ = os.Stderr.WriteString(chunk)
		}
	case "survivor":
		// The root exits immediately while a descendant keeps the inherited
		// stdout/stderr handles open. Only proven tree containment can unblock
		// the reader.
		self, err := os.Executable()
		if err != nil {
			os.Exit(8)
		}
		child := exec.Command(self, "-test.run=TestProbeHelperProcess")
		child.Env = append(os.Environ(), probeHelperEnv+"=sleep")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(9)
		}
		_, _ = os.Stdout.WriteString("spawned\n")
	}
}

func probeHelper(t *testing.T, mode string, timeout time.Duration, maxBytes int) (ProbeOutput, error) {
	t.Helper()

	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}

	env := append(MinimalEnv(os.Environ()), probeHelperEnv+"="+mode)
	return RunProbe(context.Background(), ProbeSpec{
		Executable: executable,
		Args:       []string{"-test.run=TestProbeHelperProcess"},
		Dir:        t.TempDir(),
		Env:        env,
		Timeout:    timeout,
		MaxBytes:   maxBytes,
	})
}

func TestRunProbeCapturesStdout(t *testing.T) {
	output, err := probeHelper(t, "version", 4*time.Second, DefaultMaxOutputBytes)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if output.TimedOut {
		t.Fatal("probe timed out")
	}
	if output.ExitCode != 0 {
		t.Fatalf("exit code = %d", output.ExitCode)
	}
	if version := parseVersion(output); version != "0.52.1" {
		t.Fatalf("version = %q from %q", version, output.Stdout)
	}
}

func TestRunProbeCapsOversizedOutput(t *testing.T) {
	output, err := probeHelper(t, "oversize", 4*time.Second, 1024)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if !output.Truncated {
		t.Fatal("oversized output was not flagged")
	}
	if len(output.Stdout) != 1024 {
		t.Fatalf("stdout size = %d, want 1024", len(output.Stdout))
	}
}

func TestRunProbeTerminatesOnDeadline(t *testing.T) {
	const budget = 600 * time.Millisecond
	started := time.Now()
	output, err := probeHelper(t, "sleep", budget, DefaultMaxOutputBytes)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if !output.TimedOut {
		t.Fatal("sleeping probe was not reported as timed out")
	}
	// Allow small OS scheduler jitter (<= 150ms) but enforce the single
	// end-to-end deadline bound tightly (no multi-second post-deadline grace).
	if elapsed > budget+150*time.Millisecond {
		t.Fatalf("deadline was not enforced tightly: elapsed %s > %s", elapsed, budget+150*time.Millisecond)
	}
}

func TestRunProbeShortTimeoutClampsAndBoundsDeadline(t *testing.T) {
	const budget = 120 * time.Millisecond
	started := time.Now()
	output, _ := probeHelper(t, "sleep", budget, DefaultMaxOutputBytes)
	elapsed := time.Since(started)
	if !output.TimedOut {
		t.Fatal("short-timeout sleeping probe was not marked timed out")
	}
	if elapsed > budget+250*time.Millisecond {
		t.Fatalf("short-timeout probe exceeded bound: elapsed %s > %s", elapsed, budget+250*time.Millisecond)
	}
}

func TestRunProbeClampsOversizedMaxBytesTo64KiB(t *testing.T) {
	output, err := probeHelper(t, "oversize", 4*time.Second, 256*1024)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if !output.Truncated {
		t.Fatal("output exceeding 64 KiB was not flagged truncated")
	}
	if captured := len(output.Stdout) + len(output.Stderr); captured > MaxOutputBytes {
		t.Fatalf("captured %d bytes, exceeds hard 64 KiB cap (%d)", captured, MaxOutputBytes)
	}
}

func TestRunProbeReportsNonZeroExitAndStderr(t *testing.T) {
	output, err := probeHelper(t, "stderr-exit", 4*time.Second, DefaultMaxOutputBytes)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if output.TimedOut {
		t.Fatal("probe timed out")
	}
	if output.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", output.ExitCode)
	}
	if string(output.Stderr) == "" {
		t.Fatal("stderr was not captured")
	}
}

// Both streams share one budget: a probe cannot capture 64 KiB per stream.
func TestRunProbeEnforcesOneCombinedOutputBudget(t *testing.T) {
	output, err := probeHelper(t, "both-streams", 4*time.Second, 1024)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if !output.Truncated {
		t.Fatal("combined overflow was not flagged")
	}
	if captured := len(output.Stdout) + len(output.Stderr); captured > 1024 {
		t.Fatalf("captured %d bytes across both streams, want at most 1024", captured)
	}
}

// A descendant that survives the root must not stall the probe: containment is
// established before the probe runs and proven gone before the readers finish.
func TestRunProbeIsNotStalledBySurvivingDescendant(t *testing.T) {
	started := time.Now()
	output, err := probeHelper(t, "survivor", 5*time.Second, DefaultMaxOutputBytes)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if output.TimedOut {
		t.Fatal("probe timed out")
	}
	if output.ExitCode != 0 {
		t.Fatalf("exit code = %d", output.ExitCode)
	}
	if !strings.Contains(string(output.Stdout), "spawned") {
		t.Fatalf("stdout = %q", output.Stdout)
	}
	if elapsed > DefaultProbeTimeout {
		t.Fatalf("surviving descendant stalled the probe for %s", elapsed)
	}
}

func TestRunProbeRejectsTimeoutBeyondTheHardBound(t *testing.T) {
	_, err := RunProbe(context.Background(), ProbeSpec{
		Executable: "/definitely/missing/binary",
		Timeout:    MaxProbeTimeout + time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("overlong timeout error = %v", err)
	}
}

func TestRunProbeRequiresExecutable(t *testing.T) {
	if _, err := RunProbe(context.Background(), ProbeSpec{}); err == nil {
		t.Fatal("empty executable was accepted")
	}
	if _, err := RunProbe(context.Background(), ProbeSpec{Executable: "/definitely/missing/binary"}); err == nil {
		t.Fatal("missing executable was accepted")
	}
}

func TestFindExecutableResolvesOnlyRealFiles(t *testing.T) {
	dir := t.TempDir()
	if path, ok := FindExecutable("definitely-absent-cli", []string{dir}); ok || path != "" {
		t.Fatalf("absent CLI resolved to %q", path)
	}

	if err := os.Mkdir(filepath.Join(dir, "claude"), 0o700); err != nil {
		t.Fatalf("create shim directory: %v", err)
	}
	if path, ok := FindExecutable("claude", []string{dir}); ok || path != "" {
		t.Fatalf("directory matched as an executable: %q", path)
	}
}
