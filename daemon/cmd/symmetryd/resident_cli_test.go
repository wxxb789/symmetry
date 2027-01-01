package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
)

// startResident serves command as the resident owner of statePath. The returned
// stop cancels it and waits for every command to drain.
func startResident(t testing.TB, statePath string, command resident.Command) (stop func()) {
	t.Helper()
	// As serve does: the lock below must not be what creates the state directory.
	if err := config.EnsurePrivateStateDir(statePath); err != nil {
		t.Fatal(err)
	}
	endpoint, err := localipc.Resolve(statePath, "serve")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := oslock.Acquire(filepath.Join(filepath.Dir(statePath), "resident", "state.db.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	server, err := resident.New(resident.Config{Endpoint: endpoint, Version: version, Command: command, Log: io.Discard,
		OnReady: func() { close(ready) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, lock) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("resident serve: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("resident serve did not drain")
		}
		_ = lock.Release()
	}
	t.Cleanup(stop)
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("resident serve exited: %v", err)
	}
	return stop
}

func TestStateFlagSelectsTheResidentDatabase(t *testing.T) {
	absolute, err := filepath.Abs("other.db")
	if err != nil {
		t.Fatal(err)
	}
	fromEnv := filepath.Join(t.TempDir(), "env.db")
	t.Setenv("SYMMETRY_STATE_DB", fromEnv)
	cases := []struct {
		args      []string
		wantPath  string
		rewritten []string
	}{
		{[]string{"gdd", "--state", "other.db"}, absolute, []string{"gdd", "--state", absolute}},
		{[]string{"gdd", "-state", "other.db"}, absolute, []string{"gdd", "-state", absolute}},
		{[]string{"gdd", "--state=other.db"}, absolute, []string{"gdd", "--state=" + absolute}},
		{[]string{"gdd", "-state=other.db"}, absolute, []string{"gdd", "-state=" + absolute}},
		{[]string{"workroom", "--", "agent", "--state", "x"}, fromEnv, []string{"workroom", "--", "agent", "--state", "x"}},
		{[]string{"gdd"}, fromEnv, []string{"gdd"}},
	}
	for _, test := range cases {
		original := slices.Clone(test.args)
		path, err := clientStatePath(test.args)
		if err != nil || path != test.wantPath {
			t.Errorf("%v: path = %q %v", original, path, err)
		}
		if got := rewriteStateFlag(test.args, path); !slices.Equal(got, test.rewritten) || !slices.Equal(test.args, original) {
			t.Errorf("%v: rewritten = %v, input now %v", original, got, test.args)
		}
	}
}

func TestOnlyRuntimeSubcommandsAreForwarded(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"worktree", "harness", "workroom", "collect", "gdd", "mcp-proxy", "heartbeat"} {
		if !isRuntimeSubcommand(name) {
			t.Errorf("%s is not forwarded", name)
		}
	}
	for _, name := range []string{"serve", "enroll", "probe", "recover", "status", "version"} {
		if isRuntimeSubcommand(name) {
			t.Errorf("%s is forwarded", name)
		}
	}
}

func TestForwardedCommandsStreamOutputAndReturnTheResidentError(t *testing.T) {
	t.Parallel()
	statePath := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	startResident(t, statePath, func(_ context.Context, argv []string, stdio resident.Streams) error {
		fmt.Fprint(stdio.Stdout, strings.Join(argv, "|"))
		fmt.Fprint(stdio.Stderr, "diagnostic")
		if argv[0] == "gdd" {
			return errors.New("checkpoint refused")
		}
		return nil
	})
	var stdout, stderr strings.Builder
	if err := runViaResident(testContext(t), []string{"collect", "--state=" + statePath, "--once"}, nil, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "collect|--state="+statePath+"|--once" || stderr.String() != "diagnostic" {
		t.Fatalf("stdout = %q stderr = %q", stdout.String(), stderr.String())
	}
	err := runViaResident(testContext(t), []string{"gdd", "--state", statePath}, nil, io.Discard, io.Discard)
	var exit *resident.ExitError
	if !errors.As(err, &exit) || !strings.Contains(err.Error(), "checkpoint refused") {
		t.Fatalf("err = %v", err)
	}
}

func TestRuntimeCommandWithoutServeSaysHowToStartIt(t *testing.T) {
	t.Parallel()
	existing := filepath.Join(testkit.PrivateTempDir(t), "private")
	if err := config.EnsurePrivateStateDir(filepath.Join(existing, "state.db")); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{
		"existing state directory": existing,
		"missing state directory":  filepath.Join(testkit.PrivateTempDir(t), "private"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			statePath := filepath.Join(dir, "state.db")
			err := runViaResident(testContext(t), []string{"worktree", "status", "--state", statePath}, nil, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "symmetryd serve is not running") || !strings.Contains(err.Error(), "start it with") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// The client only verifies: a missing state directory stays missing.
func TestRuntimeCommandDoesNotCreateTheStateDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(testkit.PrivateTempDir(t), "v2")
	err := runViaResident(testContext(t), []string{"worktree", "status", "--state", filepath.Join(dir, "state.db")}, nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "symmetryd serve is not running") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the client created the state directory: %v", err)
	}
}

// A local IPC client must not be able to make the resident run anything else.
func TestResidentRefusesCommandsItDoesNotServe(t *testing.T) {
	t.Parallel()
	dispatch := residentDispatch(&daemonRuntime{})
	cases := map[string][]string{
		"cannot execute":   {"serve", "enroll", "recover", "status", "bogus"},
		"cannot be nested": {"heartbeat --interval 1s", "heartbeat -interval=1s"},
	}
	for want, commands := range cases {
		for _, command := range commands {
			err := dispatch(context.Background(), strings.Fields(command), resident.Streams{})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", command, err)
			}
		}
	}
}
