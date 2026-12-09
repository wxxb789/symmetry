package harness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

const (
	// DefaultProbeTimeout bounds one discovery probe end to end.
	DefaultProbeTimeout = 5 * time.Second
	// MaxProbeTimeout is the hard upper bound a caller may request. A probe that
	// needs longer is not a bounded discovery probe.
	MaxProbeTimeout = 5 * time.Second
	// DefaultMaxOutputBytes bounds stdout+stderr combined for one probe.
	DefaultMaxOutputBytes = 64 * 1024
	// probePipeGrace bounds how long a probe waits for inherited pipe handles to
	// close once the process tree is proven gone.
	probePipeGrace = 2 * time.Second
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
// could not be started, contained, or proven gone; a non-zero exit code is
// ordinary output.
type ProbeFunc func(ctx context.Context, spec ProbeSpec) (ProbeOutput, error)

// ErrContainmentUnproven reports that the probe's process tree could not be
// proven terminated. Callers must not project readiness from such a probe.
var ErrContainmentUnproven = errors.New("harness: probe containment could not be proven")

// RunProbe executes spec with no shell interpolation, a minimal environment,
// an explicit working directory, and process-tree containment established
// before the child executes untrusted code.
func RunProbe(ctx context.Context, spec ProbeSpec) (ProbeOutput, error) {
	if strings.TrimSpace(spec.Executable) == "" {
		return ProbeOutput{}, errors.New("harness: probe executable is required")
	}
	if spec.Timeout <= 0 {
		spec.Timeout = DefaultProbeTimeout
	}
	if spec.Timeout > MaxProbeTimeout {
		return ProbeOutput{}, fmt.Errorf("harness: probe timeout %s exceeds the %s bound", spec.Timeout, MaxProbeTimeout)
	}
	if spec.MaxBytes <= 0 {
		spec.MaxBytes = DefaultMaxOutputBytes
	}

	budget := &outputBudget{remaining: spec.MaxBytes}
	stdout := &cappedBuffer{budget: budget}
	stderr := &cappedBuffer{budget: budget}

	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("probe stdout pipe: %w", err)
	}
	defer stdoutRead.Close()
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		stdoutWrite.Close()
		return ProbeOutput{}, fmt.Errorf("probe stderr pipe: %w", err)
	}
	defer stderrRead.Close()

	tree, err := proc.StartTree(proc.Spec{
		Path:   spec.Executable,
		Args:   spec.Args,
		Dir:    spec.Dir,
		Env:    spec.Env,
		Stdout: stdoutWrite,
		Stderr: stderrWrite,
	})
	// The child owns the write ends now; keeping them open in the parent would
	// mask end-of-file until the daemon itself exits.
	stdoutWrite.Close()
	stderrWrite.Close()
	if err != nil {
		return ProbeOutput{}, fmt.Errorf("start probe %s: %w", filepath.Base(spec.Executable), err)
	}

	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		_, _ = io.Copy(stdout, stdoutRead)
	}()
	go func() {
		defer readers.Done()
		_, _ = io.Copy(stderr, stderrRead)
	}()

	output := ProbeOutput{}
	exited := make(chan struct{})
	go func() {
		_ = tree.Wait()
		close(exited)
	}()

	timer := time.NewTimer(spec.Timeout)
	defer timer.Stop()
	select {
	case <-exited:
	case <-ctx.Done():
		output.TimedOut = true
	case <-timer.C:
		output.TimedOut = true
	}

	// Always terminate and prove the whole tree gone: a descendant of a
	// "successful" probe must not survive with the daemon's pipe handles.
	stopCtx, cancel := context.WithTimeout(context.Background(), probePipeGrace)
	defer cancel()
	if err := tree.Stop(stopCtx, probePipeGrace); err != nil {
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = budget.truncated()
		return output, fmt.Errorf("%w: %v", ErrContainmentUnproven, err)
	}

	readersDone := make(chan struct{})
	go func() {
		readers.Wait()
		close(readersDone)
	}()
	select {
	case <-readersDone:
	case <-time.After(probePipeGrace):
		// A surviving holder of the pipe would otherwise stall discovery. The
		// tree is proven gone, so the report is bounded even if a handle leaked
		// through an unrelated process.
		budget.markTruncated()
	}

	output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
	output.Truncated = budget.truncated()
	if output.TimedOut {
		return output, nil
	}
	output.ExitCode = tree.ExitCode()
	return output, nil
}

// outputBudget enforces one combined byte budget across both streams.
type outputBudget struct {
	mu        sync.Mutex
	remaining int
	dropped   bool
}

func (b *outputBudget) take(requested int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if requested <= 0 {
		return 0
	}
	if b.remaining <= 0 {
		b.dropped = true
		return 0
	}
	granted := requested
	if granted > b.remaining {
		granted = b.remaining
		b.dropped = true
	}
	b.remaining -= granted
	return granted
}

func (b *outputBudget) markTruncated() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropped = true
}

func (b *outputBudget) truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// cappedBuffer keeps the bytes the shared budget grants and discards the rest
// without growing, so a chatty CLI can never exhaust daemon memory.
type cappedBuffer struct {
	mu     sync.Mutex
	budget *outputBudget
	buffer []byte
}

func (c *cappedBuffer) Write(chunk []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	granted := c.budget.take(len(chunk))
	if granted > 0 {
		c.buffer = append(c.buffer, chunk[:granted]...)
	}
	return len(chunk), nil
}

func (c *cappedBuffer) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buffer...)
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

var minimalEnvAllowed = map[string]struct{}{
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

// MinimalEnv keeps only the variables a CLI needs to start. Nothing that can
// carry a provider credential or an inherited loader injection survives.
func MinimalEnv(base []string) []string {
	selected := make([]string, 0, len(minimalEnvAllowed))
	for _, entry := range base {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		upper := strings.ToUpper(key)
		if _, ok := minimalEnvAllowed[upper]; !ok {
			continue
		}
		selected = append(selected, upper+"="+value)
	}
	return normalizeEnv(selected)
}
