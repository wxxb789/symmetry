package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
)

func TestRuntimeSubcommandClassification(t *testing.T) {
	for _, name := range []string{"worktree", "harness", "workroom", "collect", "gdd", "mcp-proxy", "heartbeat"} {
		if !isRuntimeSubcommand(name) {
			t.Fatalf("%s must be forwarded to the resident daemon", name)
		}
	}
	for _, name := range []string{"serve", "enroll", "probe", "recover", "status", "version", "launch", "claim", "release"} {
		if isRuntimeSubcommand(name) {
			t.Fatalf("%s must stay an offline command", name)
		}
	}
}

func TestLegacyOperatorCLICommandsHaveNoDispatchPath(t *testing.T) {
	for _, name := range []string{"launch", "claim", "release"} {
		if _, ok := residentCommands[name]; ok {
			t.Fatalf("residentCommands still dispatches legacy %q", name)
		}
		var stdout, stderr bytes.Buffer
		err := run([]string{name, "--path", ".", "--run", "run-1", "--session", "session-1"}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
			t.Fatalf("legacy %s CLI dispatch = %v, want unknown subcommand", name, err)
		}
		dispatch := residentDispatch(&daemonRuntime{})
		err = dispatch(context.Background(), []string{name, "--path", "."}, resident.Streams{})
		if err == nil || !strings.Contains(err.Error(), "cannot execute") {
			t.Fatalf("resident dispatch for legacy %q = %v, want refusal", name, err)
		}
	}
}

func TestStateFlagValueStopsAtCommandSeparator(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "long", args: []string{"workroom", "--state", "a.db", "--run", "r"}, want: "a.db"},
		{name: "equals", args: []string{"collect", "--state=b.db"}, want: "b.db"},
		{name: "single dash", args: []string{"gdd", "-state", "c.db"}, want: "c.db"},
		{name: "supervised args", args: []string{"workroom", "--", "--state", "not-a-flag"}, want: ""},
		{name: "absent", args: []string{"harness", "status"}, want: ""},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := stateFlagValue(test.args); got != test.want {
				t.Fatalf("stateFlagValue(%v) = %q, want %q", test.args, got, test.want)
			}
		})
	}
}

func TestRewriteStateFlagUsesTheResolvedAbsolutePath(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "state.db")
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "separate value",
			args: []string{"workroom", "--state", "rel.db", "--run", "r"},
			want: []string{"workroom", "--state", absolute, "--run", "r"},
		},
		{
			name: "equals value",
			args: []string{"collect", "--state=rel.db"},
			want: []string{"collect", "--state=" + absolute},
		},
		{
			name: "supervised separator",
			args: []string{"workroom", "--", "--state", "keep"},
			want: []string{"workroom", "--", "--state", "keep"},
		},
		{
			name: "absent",
			args: []string{"harness", "status"},
			want: []string{"harness", "status"},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			original := append([]string(nil), test.args...)
			got := rewriteStateFlag(test.args, absolute)
			if strings.Join(got, "\x00") != strings.Join(test.want, "\x00") {
				t.Fatalf("rewriteStateFlag(%v) = %v, want %v", original, got, test.want)
			}
			if strings.Join(test.args, "\x00") != strings.Join(original, "\x00") {
				t.Fatalf("rewriteStateFlag mutated its input: %v", test.args)
			}
		})
	}
}

func TestRunViaResidentForwardsTheResolvedStatePath(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	t.Setenv("SYMMETRY_STATE_DB", statePath)
	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	lock, err := oslock.Acquire(filepath.Join(t.TempDir(), "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("leader lock: %v", err)
	}
	defer lock.Release()
	seen := make(chan string, 1)
	command := func(_ context.Context, argv []string, stdio resident.Streams) error {
		seen <- strings.Join(argv, " ")
		return nil
	}
	server, err := resident.New(resident.Config{Endpoint: endpoint, Version: "test", Command: command, DrainTimeout: time.Second})
	if err != nil {
		t.Fatalf("new resident server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, lock) }()
	waitResidentHealth(t, endpoint)

	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	relative, err := filepath.Rel(workingDir, statePath)
	if err != nil {
		t.Fatalf("relative state path: %v", err)
	}
	if err := runViaResident(context.Background(), []string{"harness", "--state", relative, "status"}, io.Discard, io.Discard); err != nil {
		t.Fatalf("forward: %v", err)
	}
	select {
	case argv := <-seen:
		if !strings.Contains(argv, statePath) || strings.Contains(argv, "relative.db") {
			t.Fatalf("resident saw %q, want the resolved state path", argv)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resident did not execute the command")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestRunViaResidentFailsClosedWithoutServe(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	t.Setenv("SYMMETRY_STATE_DB", statePath)
	var stdout, stderr bytes.Buffer
	err := runViaResident(context.Background(), []string{"worktree", "status", "--state", statePath}, &stdout, &stderr)
	if err == nil {
		t.Fatal("runtime command succeeded without a resident daemon")
	}
	if !strings.Contains(err.Error(), "symmetryd serve is not running") || !strings.Contains(err.Error(), "start it with") {
		t.Fatalf("error is not actionable: %v", err)
	}
}

func TestRunViaResidentStreamsThroughProductionFraming(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	t.Setenv("SYMMETRY_STATE_DB", statePath)
	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	lock, err := oslock.Acquire(filepath.Join(t.TempDir(), "resident.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("leader lock: %v", err)
	}
	defer lock.Release()

	command := func(_ context.Context, argv []string, stdio resident.Streams) error {
		_, _ = fmt.Fprintf(stdio.Stdout, "argv=%s", strings.Join(argv, ","))
		_, _ = fmt.Fprint(stdio.Stderr, "progress")
		if argv[0] == "gdd" {
			return errors.New("gdd refused")
		}
		return nil
	}
	server, err := resident.New(resident.Config{Endpoint: endpoint, Version: "test", Command: command, DrainTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("new resident server: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, lock) }()
	waitResidentHealth(t, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runViaResident(context.Background(), []string{"harness", "status"}, &stdout, &stderr); err != nil {
		t.Fatalf("forward harness status: %v", err)
	}
	if stdout.String() != "argv=harness,status" || stderr.String() != "progress" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	stdout.Reset()
	err = runViaResident(context.Background(), []string{"gdd", "checkpoint"}, &stdout, &stderr)
	var exitErr *resident.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(exitErr.Error(), "gdd refused") {
		t.Fatalf("exit error = %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func waitResidentHealth(t *testing.T, endpoint localipc.Endpoint) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := resident.CheckHealth(context.Background(), endpoint); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("resident endpoint never became healthy")
}

func TestClientStatePathHonorsExplicitFlag(t *testing.T) {
	t.Setenv("SYMMETRY_STATE_DB", filepath.Join(t.TempDir(), "default.db"))
	explicit := filepath.Join(t.TempDir(), "explicit.db")
	got, err := clientStatePath([]string{"collect", "--state", explicit})
	if err != nil {
		t.Fatalf("clientStatePath: %v", err)
	}
	if got != explicit {
		t.Fatalf("clientStatePath = %q, want %q", got, explicit)
	}
	abs, err := filepath.Abs(explicit)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	if got != abs {
		t.Fatalf("clientStatePath = %q, want absolute %q", got, abs)
	}
}
