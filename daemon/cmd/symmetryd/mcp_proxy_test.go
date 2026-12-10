package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A signal-cancelled proxy must not wait for another JSON-RPC frame: the blocked
// stdin read is unblocked by closing the reader.
func TestReadMCPFramesReturnsOnCancelWithIdleStdin(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- readMCPFrames(ctx, reader, func([]byte) error {
			called <- struct{}{}
			return nil
		})
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled proxy returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled proxy stayed blocked on stdin")
	}
	select {
	case <-called:
		t.Fatal("handler ran without an inbound frame")
	default:
	}
}

func TestReadMCPFramesForwardsEachLineAndStopsOnHandlerError(t *testing.T) {
	stdin := filepath.Join(t.TempDir(), "frames.txt")
	if err := os.WriteFile(stdin, []byte("{\"id\":1}\n\n{\"id\":2}\n{\"id\":3}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(stdin)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	var seen []string
	stop := errors.New("stop")
	err = readMCPFrames(context.Background(), file, func(line []byte) error {
		seen = append(seen, string(line))
		if string(line) == `{"id":2}` {
			return stop
		}
		return nil
	})

	if !errors.Is(err, stop) {
		t.Fatalf("handler error = %v, want stop", err)
	}
	if want := []string{`{"id":1}`, `{"id":2}`}; strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("forwarded frames = %#v, want %#v", seen, want)
	}
}
