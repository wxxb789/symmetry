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
	// MaxOutputBytes is the hard absolute ceiling on stdout+stderr combined.
	MaxOutputBytes = 64 * 1024
	// probeCleanupReserve holds cleanup budget (stop + pipe drain) inside the
	// single end-to-end probe deadline so cleanup never exceeds the total cap.
	probeCleanupReserve = 250 * time.Millisecond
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
// before the child executes untrusted code. One single end-to-end deadline
// bounds process creation, execution, tree termination, and pipe drain.
func RunProbe(ctx context.Context, spec ProbeSpec) (ProbeOutput, error) {
	if strings.TrimSpace(spec.Executable) == "" {
		return ProbeOutput{}, errors.New("harness: probe executable is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if spec.Timeout <= 0 {
		spec.Timeout = DefaultProbeTimeout
	}
	if spec.Timeout > MaxProbeTimeout {
		return ProbeOutput{}, fmt.Errorf("harness: probe timeout %s exceeds the %s bound", spec.Timeout, MaxProbeTimeout)
	}
	if spec.MaxBytes <= 0 || spec.MaxBytes > MaxOutputBytes {
		spec.MaxBytes = DefaultMaxOutputBytes
	}

	// Start ONE single end-to-end deadline BEFORE process creation so startup,
	// execution, tree stop, and pipe drain all fit inside spec.Timeout (<= 5s).
	probeCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	defer cancel()
	deadline, _ := probeCtx.Deadline()
	if err := probeCtx.Err(); err != nil {
		return ProbeOutput{TimedOut: true}, nil
	}

	// Reserve cleanup time inside the same end-to-end deadline so a sleeping
	// child is interrupted early enough for Stop + pipe drain to finish before
	// deadline expires.
	reserve := probeCleanupReserve
	if half := spec.Timeout / 3; half < reserve {
		reserve = half
	}
	runDeadline := deadline.Add(-reserve)
	if !runDeadline.After(time.Now()) {
		runDeadline = deadline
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

	type startResult struct {
		tree *proc.Tree
		err  error
	}
	started := make(chan startResult, 1)
	go func() {
		t, startErr := proc.StartTree(proc.Spec{
			Path:         spec.Executable,
			Args:         spec.Args,
			Dir:          spec.Dir,
			Env:          spec.Env,
			Stdout:       stdoutWrite,
			Stderr:       stderrWrite,
			StartContext: probeCtx,
		})
		started <- startResult{tree: t, err: startErr}
	}()

	var tree *proc.Tree
	select {
	case res := <-started:
		// The child owns the write ends now; keeping them open in the parent
		// would mask end-of-file until the daemon itself exits.
		_ = stdoutWrite.Close()
		_ = stderrWrite.Close()
		if res.err != nil {
			return ProbeOutput{}, fmt.Errorf("start probe %s: %w", filepath.Base(spec.Executable), res.err)
		}
		tree = res.tree
	case <-probeCtx.Done():
		// Deadline expired while StartTree was still blocked in synchronous
		// process creation. Return immediately without extending the deadline,
		// and clean up any late-started process tree asynchronously.
		go func() {
			res := <-started
			_ = stdoutWrite.Close()
			_ = stderrWrite.Close()
			if res.tree != nil {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer stopCancel()
				_ = res.tree.Stop(stopCtx, time.Second)
			}
		}()
		return ProbeOutput{TimedOut: true}, fmt.Errorf("%w: probe startup exceeded deadline", ErrContainmentUnproven)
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

	runWait := time.Until(runDeadline)
	if runWait < 0 {
		runWait = 0
	}
	runTimer := time.NewTimer(runWait)
	defer runTimer.Stop()
	select {
	case <-exited:
	case <-probeCtx.Done():
		output.TimedOut = true
	case <-runTimer.C:
		output.TimedOut = true
	}

	// Always terminate and prove the whole tree gone within the exact SAME
	// absolute end-to-end deadline (zero post-deadline grace extensions).
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	stopGrace := remaining / 2
	stopCtx, stopCancel := context.WithDeadline(context.Background(), deadline)
	defer stopCancel()
	if err := tree.Stop(stopCtx, stopGrace); err != nil {
		// Synchronous containment proof missed the tight probe deadline.
		// Only schedule a background Stop retry on platforms with a retained
		// OS handle (Windows Job Object); on POSIX, Stop has already delivered
		// SIGKILL to -pgid and retrying Stop against a raw numeric PGID risks
		// signaling an unrelated recycled process group.
		if tree.HasRetainedHandle() {
			go func(t *proc.Tree) {
				bgCtx, bgCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer bgCancel()
				_ = t.Stop(bgCtx, 0)
			}(tree)
		}
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = budget.truncated()
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		return output, fmt.Errorf("%w: %v", ErrContainmentUnproven, err)
	}

	readersDone := make(chan struct{})
	go func() {
		readers.Wait()
		close(readersDone)
	}()
	drainWait := time.Until(deadline)
	if drainWait < 0 {
		drainWait = 0
	}
	drainTimer := time.NewTimer(drainWait)
	defer drainTimer.Stop()
	select {
	case <-readersDone:
	case <-probeCtx.Done():
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = budget.truncated()
		return output, fmt.Errorf("%w: inherited probe pipe stayed open past deadline", ErrContainmentUnproven)
	case <-drainTimer.C:
		// An inherited pipe handle is still open after tree stop: descendant
		// containment is not proven (e.g. a child escaped its process group on
		// Unix). Fail closed instead of treating a leaked pipe as benign.
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		output.Stdout, output.Stderr = stdout.snapshot(), stderr.snapshot()
		output.Truncated = budget.truncated()
		return output, fmt.Errorf("%w: inherited probe pipe stayed open past deadline", ErrContainmentUnproven)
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
