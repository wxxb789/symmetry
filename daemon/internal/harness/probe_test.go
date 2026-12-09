package harness

import (
	"context"
	"os"
	"path/filepath"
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
	output, err := probeHelper(t, "version", 30*time.Second, DefaultMaxOutputBytes)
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
	output, err := probeHelper(t, "oversize", 30*time.Second, 1024)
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
	started := time.Now()
	output, err := probeHelper(t, "sleep", 300*time.Millisecond, DefaultMaxOutputBytes)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("run probe: %v", err)
	}
	if !output.TimedOut {
		t.Fatal("sleeping probe was not reported as timed out")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("deadline was not enforced: %s", elapsed)
	}
}

func TestRunProbeReportsNonZeroExitAndStderr(t *testing.T) {
	output, err := probeHelper(t, "stderr-exit", 30*time.Second, DefaultMaxOutputBytes)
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
