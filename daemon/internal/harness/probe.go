package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultProbeTimeout bounds one discovery probe end to end.
	DefaultProbeTimeout = 5 * time.Second
	// DefaultMaxOutputBytes bounds each captured probe stream.
	DefaultMaxOutputBytes = 64 * 1024
	// probeKillGrace bounds how long a timed-out probe may take to disappear.
	probeKillGrace = 2 * time.Second
)

// ProbeSpec is one bounded, shell-free CLI invocation.
type ProbeSpec struct {
	Executable string
	Args       []string
	Dir        string
	Env        []string
	Timeout    time.Duration
	MaxBytes   int
}

// ProbeOutput is what a bounded probe captured.
type ProbeOutput struct {
	Stdout    []byte
	Stderr    []byte
	ExitCode  int
	Truncated bool
	TimedOut  bool
}

// ProbeFunc runs one bounded probe. It returns an error only when the process
// could not be started or reaped; a non-zero exit code is ordinary output.
type ProbeFunc func(ctx context.Context, spec ProbeSpec) (ProbeOutput, error)

// RunProbe executes spec with no shell interpolation, a minimal environment,
// an explicit working directory, and process-tree cleanup on deadline.
func RunProbe(ctx context.Context, spec ProbeSpec) (ProbeOutput, error) {
	if strings.TrimSpace(spec.Executable) == "" {
		return ProbeOutput{}, errors.New("harness: probe executable is required")
	}
	if spec.Timeout <= 0 {
		spec.Timeout = DefaultProbeTimeout
	}
	if spec.MaxBytes <= 0 {
		spec.MaxBytes = DefaultMaxOutputBytes
	}

	stdout := &cappedBuffer{limit: spec.MaxBytes}
	stderr := &cappedBuffer{limit: spec.MaxBytes}

	command := exec.Command(spec.Executable, spec.Args...)
	command.Dir = spec.Dir
	command.Env = spec.Env
	command.Stdout = stdout
	command.Stderr = stderr

	process, err := startProbeProcess(command)
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("start probe %s: %w", filepath.Base(spec.Executable), err)
	}

	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	timer := time.NewTimer(spec.Timeout)
	defer timer.Stop()

	output := ProbeOutput{}
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		process.terminate()
		waitForProbe(done, command)
		process.close()
		output.TimedOut = true
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = stdout.truncated() || stderr.truncated()
		return output, nil
	case <-timer.C:
		process.terminate()
		waitForProbe(done, command)
		process.close()
		output.TimedOut = true
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = stdout.truncated() || stderr.truncated()
		return output, nil
	}

	process.close()
	output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
	output.Truncated = stdout.truncated() || stderr.truncated()
	output.ExitCode = command.ProcessState.ExitCode()
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) {
			return output, fmt.Errorf("wait for probe %s: %w", filepath.Base(spec.Executable), waitErr)
		}
	}
	return output, nil
}

func waitForProbe(done <-chan error, command *exec.Cmd) {
	select {
	case <-done:
	case <-time.After(probeKillGrace):
		if command.Process != nil {
			_ = command.Process.Kill()
		}
		<-done
	}
}

// cappedBuffer keeps the first limit bytes and discards the rest without
// growing, so a chatty CLI can never exhaust daemon memory.
type cappedBuffer struct {
	mu      sync.Mutex
	limit   int
	buffer  []byte
	dropped bool
}

func (c *cappedBuffer) Write(chunk []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	remaining := c.limit - len(c.buffer)
	if remaining > 0 {
		if len(chunk) <= remaining {
			c.buffer = append(c.buffer, chunk...)
		} else {
			c.buffer = append(c.buffer, chunk[:remaining]...)
			c.dropped = true
		}
	} else if len(chunk) > 0 {
		c.dropped = true
	}
	return len(chunk), nil
}

func (c *cappedBuffer) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buffer...)
}

func (c *cappedBuffer) truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

var _ io.Writer = (*cappedBuffer)(nil)

// FindExecutable resolves name inside dirs using the platform's executable
// suffixes. It never invokes a shell and never trusts a non-file match.
func FindExecutable(name string, dirs []string) (string, bool) {
	if name == "" {
		return "", false
	}

	if len(dirs) == 0 {
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
	}

	candidates := []string{name}
	for _, suffix := range executableSuffixes() {
		if suffix != "" {
			candidates = append(candidates, name+suffix)
		}
	}

	for _, dir := range dirs {
		for _, candidate := range candidates {
			path := filepath.Join(dir, candidate)
			info, err := os.Stat(path)
			if err != nil || info.IsDir() || !executableFile(info) {
				continue
			}
			return path, true
		}
	}
	return "", false
}

// MinimalEnv keeps only the variables a CLI needs to start. Nothing that can
// carry a provider credential or an inherited loader injection survives.
func MinimalEnv(base []string) []string {
	allowed := map[string]struct{}{
		"PATH":        {},
		"PATHEXT":     {},
		"HOME":        {},
		"USERPROFILE": {},
		"TMPDIR":      {},
		"TEMP":        {},
		"TMP":         {},
		"SYSTEMROOT":  {},
		"WINDIR":      {},
		"COMSPEC":     {},
		"LANG":        {},
		"LC_ALL":      {},
		"TZ":          {},
	}

	selected := make(map[string]string)
	for _, entry := range base {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		upper := strings.ToUpper(key)
		if _, ok := allowed[upper]; !ok {
			continue
		}
		selected[upper] = value
	}

	keys := make([]string, 0, len(selected))
	for key := range selected {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+selected[key])
	}
	return env
}
