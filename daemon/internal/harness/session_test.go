package harness

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

func sessionCommand(script string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", script}
	}
	return "sh", []string{"-c", script}
}

type lineSink struct {
	mu    sync.Mutex
	lines []string
	err   error
}

func (sink *lineSink) Emit(event Event) error {
	if sink.err != nil {
		return sink.err
	}
	if event.Kind == EventLine {
		sink.mu.Lock()
		sink.lines = append(sink.lines, string(event.Line))
		sink.mu.Unlock()
	}
	return nil
}

func (sink *lineSink) Lines() []string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return append([]string(nil), sink.lines...)
}

func TestStartSessionStreamsLines(t *testing.T) {
	path, args := sessionCommand("echo session-line")
	sink := &lineSink{}
	session, err := StartSession(context.Background(), SessionSpec{
		Path: path, Args: args, StopGrace: 5 * time.Second,
	}, sink)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := session.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	lines := sink.Lines()
	if len(lines) != 1 || strings.TrimSpace(lines[0]) != "session-line" {
		t.Fatalf("lines = %v", lines)
	}
	proof, err := session.WaitStopped(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("wait stopped: %v", err)
	}
	if !proof.Proven || proof.OSMechanism != proc.Mechanism() {
		t.Fatalf("proof = %+v", proof)
	}
}

func TestStartSessionStopsLiveProcess(t *testing.T) {
	path, args := sessionCommand("sleep 120")
	if runtime.GOOS == "windows" {
		path, args = sessionCommand("ping -n 120 127.0.0.1 >NUL")
	}
	session, err := StartSession(context.Background(), SessionSpec{
		Path: path, Args: args, StopGrace: 5 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := session.Stop(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	proof, err := session.WaitStopped(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatalf("wait stopped: %v", err)
	}
	if !proof.Proven {
		t.Fatalf("proof = %+v", proof)
	}
}

func TestStartSessionDeliversStdinPipe(t *testing.T) {
	path, args := sessionCommand("cat")
	if runtime.GOOS == "windows" {
		path = "powershell"
		args = []string{"-NoProfile", "-Command", "$line=[Console]::In.ReadLine(); Write-Output $line"}
	}
	sink := &lineSink{}
	session, err := StartSession(context.Background(), SessionSpec{
		Path: path, Args: args, StdinPipe: true, StopGrace: 5 * time.Second,
	}, sink)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if session.Stdin() == nil {
		t.Fatal("stdin pipe not exposed")
	}
	if _, err := session.Stdin().Write([]byte("stdin-line\n")); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = session.Stdin().Close()
	if err := session.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.Contains(strings.Join(sink.Lines(), "\n"), "stdin-line") {
		t.Fatalf("lines = %v", sink.Lines())
	}
}

func TestStartSessionPropagatesSinkFailure(t *testing.T) {
	path, args := sessionCommand("echo sink-failure")
	sink := &lineSink{err: errors.New("sink failed")}
	session, err := StartSession(context.Background(), SessionSpec{
		Path: path, Args: args, StopGrace: 5 * time.Second,
	}, sink)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := session.Wait(); err == nil || !strings.Contains(err.Error(), "sink failed") {
		t.Fatalf("wait error = %v", err)
	}
}

func TestStartSessionRequiresExecutable(t *testing.T) {
	if _, err := StartSession(context.Background(), SessionSpec{}, nil); err == nil {
		t.Fatal("empty executable accepted")
	}
}
