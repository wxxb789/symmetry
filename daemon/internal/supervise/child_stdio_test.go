package supervise_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

func TestSinkReplacesCaptureAndItsErrorFailsTheRun(t *testing.T) {
	t.Parallel()
	refused := errors.New("sink refused the stream")
	var received bytes.Buffer
	child := command(t, childproc.Script{Stdout: "line\n"})
	child.Stdout = supervise.SinkFunc(func(_ context.Context, reader io.Reader) error {
		if _, err := io.Copy(&received, reader); err != nil {
			return err
		}
		return refused
	})
	outcome, err := supervise.Run(context.Background(), supervise.Plan{Command: child})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want the sink error", err)
	}
	if received.String() != "line\n" || len(outcome.Stdout) != 0 {
		t.Fatalf("sink got %q, outcome kept %q", received.String(), outcome.Stdout)
	}
}

func TestStdinReachesTheChild(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("prompt\n", 64<<10)
	var absent *os.File
	for name, test := range map[string]struct {
		stdin io.Reader
		want  string
	}{
		"non-file reader": {strings.NewReader(large), large},
		"typed nil file":  {absent, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			child := command(t, childproc.Script{CatStdin: true})
			child.Stdin = test.stdin
			outcome, err := supervise.Run(context.Background(), supervise.Plan{Command: child})
			if err != nil || outcome.ExitErr != nil {
				t.Fatalf("run: %v, exit: %v", err, outcome.ExitErr)
			}
			if string(outcome.Stdout) != test.want {
				t.Fatalf("child read %d bytes, want %d", len(outcome.Stdout), len(test.want))
			}
		})
	}
}

// The child must still be alive when CloseStdin runs, so that it reads the last
// line and then EOF before the supervisor tears the tree down.
func TestCloseStdinRunsOnceWhileTheChildCanStillSeeEOF(t *testing.T) {
	t.Parallel()
	for name, hookErr := range map[string]error{
		"cancelled run":      nil,
		"start hook failure": errors.New("registration refused"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var received bytes.Buffer
			drained := make(chan struct{})
			child := command(t, childproc.Script{CatStdin: true})
			child.Stdin = reader
			child.Stdout = supervise.SinkFunc(func(_ context.Context, stdout io.Reader) error {
				defer close(drained)
				_, err := io.Copy(&received, stdout)
				return err
			})
			closes := 0
			_, err = supervise.Run(ctx, supervise.Plan{
				Command: child,
				OnStarted: func(context.Context, *supervise.Handle) error {
					cancel()
					return hookErr
				},
				CloseStdin: func() {
					closes++
					_, _ = writer.WriteString("last line\n")
					_ = writer.Close()
					<-drained
				},
			})
			if !errors.Is(err, hookErr) {
				t.Fatalf("run error = %v, want %v", err, hookErr)
			}
			if closes != 1 || received.String() != "last line\n" {
				t.Fatalf("CloseStdin ran %d times, child echoed %q", closes, received.String())
			}
		})
	}
}

func TestSinkContextSurvivesCancellationAndEndsWithTheRun(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sinkCtx context.Context
	var whileDraining error
	child := command(t, childproc.Script{Hang: true})
	child.Stdout = supervise.SinkFunc(func(streamCtx context.Context, reader io.Reader) error {
		sinkCtx = streamCtx
		_, err := io.Copy(io.Discard, reader)
		whileDraining = streamCtx.Err()
		return err
	})
	if _, err := supervise.Run(ctx, supervise.Plan{
		Command:   child,
		OnStarted: func(context.Context, *supervise.Handle) error { cancel(); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if whileDraining != nil {
		t.Fatalf("sink context ended before its stream was drained: %v", whileDraining)
	}
	if sinkCtx.Err() == nil {
		t.Fatal("sink context outlived the run")
	}
}
