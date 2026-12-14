// Package supervise owns the one supervised-run lifecycle every daemon launch
// path uses: child environment policy, process-tree containment, stdout/stderr
// draining, stop proof, and durable stop receipts. Callers build a Plan; they
// never call proc.StartTree or prove a tree gone themselves.
package supervise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

// DefaultStopGrace bounds one run stop when the plan names none.
const DefaultStopGrace = 10 * time.Second

// MaxCaptureBytes bounds one captured stream when the plan names no limit.
const MaxCaptureBytes = 8 << 20

// Sink consumes one child stream until EOF.
type Sink interface {
	Consume(ctx context.Context, reader io.Reader) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(ctx context.Context, reader io.Reader) error

// Consume implements Sink.
func (fn SinkFunc) Consume(ctx context.Context, reader io.Reader) error {
	return fn(ctx, reader)
}

// Capture buffers one stream in memory up to a byte limit.
type Capture struct {
	Limit int

	mu       sync.Mutex
	buffer   bytes.Buffer
	overflow bool
}

// Consume implements Sink.
func (capture *Capture) Consume(_ context.Context, reader io.Reader) error {
	limit := capture.Limit
	if limit <= 0 {
		limit = MaxCaptureBytes
	}
	buffer := &limitedBuffer{limit: limit}
	_, err := io.Copy(buffer, reader)
	capture.mu.Lock()
	capture.overflow = capture.overflow || buffer.overflow
	capture.buffer.Write(buffer.Bytes())
	capture.mu.Unlock()
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return fmt.Errorf("capture stream: %w", err)
	}
	return nil
}

// Bytes returns a copy of the captured bytes.
func (capture *Capture) Bytes() []byte {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return append([]byte(nil), capture.buffer.Bytes()...)
}

// Overflow reports whether the capture limit truncated the stream.
func (capture *Capture) Overflow() bool {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return capture.overflow
}

type limitedBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (buffer *limitedBuffer) Write(p []byte) (int, error) {
	if buffer.Len()+len(p) > buffer.limit {
		remaining := buffer.limit - buffer.Len()
		if remaining > 0 {
			_, _ = buffer.Buffer.Write(p[:remaining])
		}
		buffer.overflow = true
		return len(p), nil
	}
	return buffer.Buffer.Write(p)
}

// Command is the exact child process a plan supervises.
type Command struct {
	Path string
	Args []string
	Dir  string
	Env  []string
	// Stdin optionally provides inheritable stdin. A non-file reader is copied
	// to a private temp file so Windows handle inheritance cannot deadlock EOF.
	Stdin io.Reader
	// Stream creates stdout/stderr pipes and drains them through Stdout/Stderr.
	Stream bool
	Stdout Sink
	Stderr Sink
	// StopGrace bounds tree termination and drain settlement.
	StopGrace time.Duration
}

// Receipt persists one OS stop proof before writer ownership may transfer.
type Receipt interface {
	RecordStop(ctx context.Context, proof proc.StopProof) error
}

// Plan is one supervised run. OnStarted runs after the child exists and before
// the supervisor waits, so callers can register control consumers, deliver
// seeds, or commit dispatch state.
type Plan struct {
	Command
	Receipt Receipt
	// OnStarted runs after the child exists and before the supervisor waits.
	OnStarted func(ctx context.Context, handle *Handle) error
	// CloseStdin, when set, runs once after the supervisor stops waiting and
	// before it proves the tree gone. It closes the caller's write end of the
	// child stdin pipe so a stdin-blocked child sees EOF during a graceful stop.
	CloseStdin func()
}

// Handle exposes the live supervised process to OnStarted.
type Handle struct {
	tree  *proc.Tree
	stdin *os.File
}

// Pid returns the root process id.
func (handle *Handle) Pid() int { return handle.tree.Pid() }

// Tree returns the underlying supervised tree for abort/steer registration.
func (handle *Handle) Tree() *proc.Tree { return handle.tree }

// Stdin returns the parent write end when the caller supplied a pipe.
func (handle *Handle) Stdin() *os.File { return handle.stdin }

// Outcome is what one supervised run established. ExitErr carries the child's
// exit status; a nil Run error means the supervision lifecycle itself held.
type Outcome struct {
	Pid     int
	ExitErr error
	Proof   proc.StopProof
	Stdout  []byte
	Stderr  []byte
}

type drain struct {
	sink   Sink
	reader *os.File
	done   chan error
}

// Run supervises one child process from start through proven stop.
func Run(ctx context.Context, plan Plan) (Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if plan.Path == "" {
		return Outcome{}, errors.New("supervise: command path is required")
	}
	grace := plan.StopGrace
	if grace <= 0 {
		grace = DefaultStopGrace
	}

	spec := proc.Spec{Path: plan.Path, Args: plan.Args, Dir: plan.Dir, Env: plan.Env, StartContext: ctx}
	var stdinClose func()
	var stdin *os.File
	switch input := plan.Stdin.(type) {
	case nil:
	case *os.File:
		if input != nil {
			spec.Stdin = input
			stdin = input
			stdinClose = func() { _ = input.Close() }
		}
	default:
		temp, err := copyStdinToTemp(input)
		if err != nil {
			return Outcome{}, err
		}
		spec.Stdin = temp
		stdinClose = func() { cleanupTempStdin(temp) }
	}
	if stdinClose != nil {
		defer stdinClose()
	}

	var drains []*drain
	var stdoutCapture, stderrCapture *Capture
	if plan.Stream {
		outReader, outWriter, err := os.Pipe()
		if err != nil {
			return Outcome{}, fmt.Errorf("create stdout pipe: %w", err)
		}
		errReader, errWriter, err := os.Pipe()
		if err != nil {
			_ = outReader.Close()
			_ = outWriter.Close()
			return Outcome{}, fmt.Errorf("create stderr pipe: %w", err)
		}
		spec.Stdout = outWriter
		spec.Stderr = errWriter
		stdoutSink := plan.Stdout
		if stdoutSink == nil {
			stdoutCapture = &Capture{}
			stdoutSink = stdoutCapture
		}
		stderrSink := plan.Stderr
		if stderrSink == nil {
			stderrCapture = &Capture{}
			stderrSink = stderrCapture
		}
		drains = append(drains,
			&drain{sink: stdoutSink, reader: outReader, done: make(chan error, 1)},
			&drain{sink: stderrSink, reader: errReader, done: make(chan error, 1)},
		)
	}

	tree, err := proc.StartTree(spec)
	if spec.Stdin != nil {
		_ = spec.Stdin.Close()
	}
	if spec.Stdout != nil {
		_ = spec.Stdout.Close()
	}
	if spec.Stderr != nil {
		_ = spec.Stderr.Close()
	}
	if err != nil {
		for _, drain := range drains {
			_ = drain.reader.Close()
		}
		return Outcome{}, fmt.Errorf("start supervised command: %w", err)
	}
	outcome := Outcome{Pid: tree.Pid()}
	handle := &Handle{tree: tree, stdin: stdin}

	// Pipe readers must always drain to EOF even after ctx ends, so a child
	// blocked writing a full pipe can never deadlock the stop proof. Work those
	// readers derive (the turn bridge spawns approval waits from them) must not
	// outlive the run, though, so this lifecycle context is cancelled when Run
	// returns instead of being an uncancellable view of ctx.
	drainCtx, cancelDrains := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelDrains()
	for _, stream := range drains {
		go func(stream *drain) {
			err := stream.sink.Consume(drainCtx, stream.reader)
			_ = stream.reader.Close()
			stream.done <- err
		}(stream)
	}

	var startedErr error
	if plan.OnStarted != nil {
		startedErr = plan.OnStarted(ctx, handle)
		if startedErr != nil {
			startedErr = fmt.Errorf("supervised start hook: %w", startedErr)
		}
	}

	waitCh, waitErr := waitOrCancel(ctx, tree, startedErr != nil)
	outcome.ExitErr = waitErr
	if waitErr == nil && ctx.Err() != nil {
		outcome.ExitErr = ctx.Err()
	}

	if plan.CloseStdin != nil {
		plan.CloseStdin()
	}
	proof, proofErr := proveStopped(ctx, tree, grace)
	if proofErr == nil {
		outcome.Proof = proof
	}
	// Join the abandoned tree-wait goroutine now that the proof made the tree
	// gone, so waitOrCancel never leaks it past Run. Without a proof the child
	// may still be alive, so only the proof error is reported there.
	var waitSettleErr error
	if proofErr == nil {
		waitSettleErr = settleWait(ctx, waitCh, grace)
	}
	// Settle drains before invoking Receipt.RecordStop so every streamed line
	// and scrubbed chunk has been consumed before the receipt releases locks.
	drainErr := settleDrains(drains, grace)
	if stdoutCapture != nil {
		outcome.Stdout = stdoutCapture.Bytes()
	}
	if stderrCapture != nil {
		outcome.Stderr = stderrCapture.Bytes()
	}
	if stdoutCapture != nil && stdoutCapture.Overflow() {
		drainErr = errors.Join(drainErr, errors.New("stdout capture exceeded its limit"))
	}
	if stderrCapture != nil && stderrCapture.Overflow() {
		drainErr = errors.Join(drainErr, errors.New("stderr capture exceeded its limit"))
	}
	receiptErr := error(nil)
	if proofErr == nil && plan.Receipt != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
		receiptErr = plan.Receipt.RecordStop(cleanupCtx, proof)
		cancel()
		if receiptErr != nil {
			receiptErr = fmt.Errorf("record stop receipt: %w", receiptErr)
		}
	}
	return outcome, errors.Join(startedErr, proofErr, receiptErr, drainErr, waitSettleErr)
}

// waitOrCancel waits for the root process, or abandons the wait when ctx ends.
// It returns the still-pending wait channel (nil when the wait already
// delivered) so Run can join that goroutine after the stop proof.
func waitOrCancel(ctx context.Context, tree *proc.Tree, skipWait bool) (<-chan error, error) {
	if skipWait {
		return nil, nil
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- tree.Wait() }()
	select {
	case err := <-waitCh:
		return nil, err
	case <-ctx.Done():
		return waitCh, nil
	}
}

// settleWait joins one abandoned tree-wait goroutine. The stop proof already
// made the tree gone, so the wait must settle; a timeout is reported instead of
// silently leaking the goroutine.
func settleWait(ctx context.Context, waitCh <-chan error, grace time.Duration) error {
	if waitCh == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	select {
	case <-waitCh:
		return nil
	case <-cleanupCtx.Done():
		return fmt.Errorf("supervised wait did not settle within %s", grace)
	}
}

func proveStopped(ctx context.Context, tree *proc.Tree, grace time.Duration) (proc.StopProof, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	proof, err := proc.ProveStopped(cleanupCtx, tree, grace)
	if err != nil {
		return proc.StopProof{}, fmt.Errorf("prove supervised tree stopped: %w", err)
	}
	return proof, nil
}

func settleDrains(drains []*drain, grace time.Duration) error {
	if len(drains) == 0 {
		return nil
	}
	deadline := time.Now().Add(grace)
	var errs []error
	for _, drain := range drains {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			select {
			case err := <-drain.done:
				if err != nil {
					errs = append(errs, err)
				}
			default:
				_ = drain.reader.Close()
				errs = append(errs, fmt.Errorf("drain stream did not settle within %s", grace))
			}
			continue
		}
		timer := time.NewTimer(remaining)
		select {
		case err := <-drain.done:
			timer.Stop()
			if err != nil {
				errs = append(errs, err)
			}
		case <-timer.C:
			_ = drain.reader.Close()
			errs = append(errs, fmt.Errorf("drain stream did not settle within %s", grace))
		}
	}
	return errors.Join(errs...)
}

func copyStdinToTemp(input io.Reader) (*os.File, error) {
	temp, err := os.CreateTemp("", "symmetry-stdin-*")
	if err != nil {
		return nil, fmt.Errorf("create stdin temp file: %w", err)
	}
	if _, err := io.Copy(temp, input); err != nil {
		path := temp.Name()
		_ = temp.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("copy stdin: %w", err)
	}
	if _, err := temp.Seek(0, io.SeekStart); err != nil {
		path := temp.Name()
		_ = temp.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("rewind stdin temp file: %w", err)
	}
	return temp, nil
}

func cleanupTempStdin(temp *os.File) {
	path := temp.Name()
	_ = temp.Close()
	_ = os.Remove(path)
}
