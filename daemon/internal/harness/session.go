package harness

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

// EventKind classifies one supervised session event.
type EventKind string

const (
	// EventLine is one stdout line, already framed by the adapter transport.
	EventLine EventKind = "line"
	// EventStderr is one stderr line. It is never adapter protocol input.
	EventStderr EventKind = "stderr"
	// EventExit reports the root exit error (empty for a clean exit).
	EventExit EventKind = "exit"
)

// Event is one decoded session event. Line is a copy owned by the event.
type Event struct {
	Kind EventKind
	Line []byte
}

// EventSink consumes supervisor-observed events. A nil sink discards them.
type EventSink interface {
	Emit(Event) error
}

// Session is one live supervised CLI process. Wait settles the current turn;
// WaitStopped proves the whole process tree gone and is the only condition
// under which a writer claim may transfer.
type Session interface {
	Pid() int
	Stdin() *os.File
	Wait() error
	Stop(ctx context.Context, grace time.Duration) error
	WaitStopped(ctx context.Context, grace time.Duration) (proc.StopProof, error)
}

// SessionSpec is the minimal stdio transport description.
type SessionSpec struct {
	Path      string
	Args      []string
	Dir       string
	Env       []string
	StdinPipe bool
	StopGrace time.Duration
}

// DefaultStopGrace bounds one adapter session stop when the caller names none.
const DefaultStopGrace = 10 * time.Second

// StartSession starts one adapter transport with separate stdout/stderr pipes
// and streams every line to sink. It is the single process shape shared by all
// stdio adapters.
func StartSession(ctx context.Context, spec SessionSpec, sink EventSink) (Session, error) {
	if spec.Path == "" {
		return nil, errors.New("harness: session executable is required")
	}
	grace := spec.StopGrace
	if grace <= 0 {
		grace = DefaultStopGrace
	}
	session := &stdioSession{grace: grace, sink: sink}
	var err error
	var inRead *os.File
	if spec.StdinPipe {
		inRead, session.stdin, err = os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("create session stdin pipe: %w", err)
		}
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		session.closeStdin()
		return nil, fmt.Errorf("create session stdout pipe: %w", err)
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		session.closeStdin()
		_ = outRead.Close()
		_ = outWrite.Close()
		return nil, fmt.Errorf("create session stderr pipe: %w", err)
	}

	tree, err := proc.StartTree(proc.Spec{
		Path:         spec.Path,
		Args:         spec.Args,
		Dir:          spec.Dir,
		Env:          spec.Env,
		Stdin:        inRead,
		Stdout:       outWrite,
		Stderr:       errWrite,
		StartContext: ctx,
	})
	if inRead != nil {
		_ = inRead.Close()
	}
	_ = outWrite.Close()
	_ = errWrite.Close()
	if err != nil {
		session.closeStdin()
		_ = outRead.Close()
		_ = errRead.Close()
		return nil, fmt.Errorf("start %s session: %w", spec.Path, err)
	}
	session.tree = tree
	session.drains.Add(2)
	go func() {
		defer session.drains.Done()
		defer outRead.Close()
		session.emitReader(EventLine, outRead)
	}()
	go func() {
		defer session.drains.Done()
		defer errRead.Close()
		session.emitReader(EventStderr, errRead)
	}()
	return session, nil
}

type stdioSession struct {
	tree      *proc.Tree
	stdin     *os.File
	stdinOnce sync.Once
	grace     time.Duration
	sink      EventSink
	drains    sync.WaitGroup
	sinkMu    sync.Mutex
	sinkErr   error
}

func (session *stdioSession) Pid() int { return session.tree.Pid() }

func (session *stdioSession) Stdin() *os.File { return session.stdin }

func (session *stdioSession) Wait() error {
	waitErr := session.tree.Wait()
	session.drains.Wait()
	session.closeStdin()
	session.emit(Event{Kind: EventExit, Line: []byte(errString(waitErr))})
	session.sinkMu.Lock()
	sinkErr := session.sinkErr
	session.sinkMu.Unlock()
	return errors.Join(waitErr, sinkErr)
}

func (session *stdioSession) Stop(ctx context.Context, grace time.Duration) error {
	if grace <= 0 {
		grace = session.grace
	}
	return session.tree.Stop(ctx, grace)
}

func (session *stdioSession) WaitStopped(ctx context.Context, grace time.Duration) (proc.StopProof, error) {
	if grace <= 0 {
		grace = session.grace
	}
	return proc.ProveStopped(ctx, session.tree, grace)
}

func (session *stdioSession) closeStdin() {
	session.stdinOnce.Do(func() {
		if session.stdin != nil {
			_ = session.stdin.Close()
		}
	})
}

func (session *stdioSession) emitReader(kind EventKind, reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		session.emit(Event{Kind: kind, Line: line})
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		session.sinkMu.Lock()
		session.sinkErr = errors.Join(session.sinkErr, fmt.Errorf("read %s stream: %w", kind, err))
		session.sinkMu.Unlock()
	}
}

func (session *stdioSession) emit(event Event) {
	if session.sink == nil {
		return
	}
	session.sinkMu.Lock()
	defer session.sinkMu.Unlock()
	if session.sinkErr != nil {
		return
	}
	if err := session.sink.Emit(event); err != nil {
		session.sinkErr = fmt.Errorf("session event sink: %w", err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
