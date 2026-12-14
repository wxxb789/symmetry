package supervise

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

func shellCommand(script string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", script}
	}
	return "sh", []string{"-c", script}
}

func echoCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return shellCommand("echo hello-supervise")
	}
	return shellCommand("printf 'hello-supervise\\n'")
}

func exitCommand(code string) (string, []string) {
	if runtime.GOOS == "windows" {
		return shellCommand("exit " + code)
	}
	return shellCommand("exit " + code)
}

func sleepCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return shellCommand("ping -n 120 127.0.0.1 >NUL")
	}
	return shellCommand("sleep 120")
}

func stdinEchoCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", "findstr hello"}
	}
	return "sh", []string{"-c", "cat"}
}

func TestRunCapturesOutputAndProvesStop(t *testing.T) {
	path, args := echoCommand()
	outcome, err := Run(context.Background(), Plan{Command: Command{Path: path, Args: args, Stream: true, StopGrace: 5 * time.Second}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if outcome.ExitErr != nil {
		t.Fatalf("exit: %v", outcome.ExitErr)
	}
	if !strings.Contains(string(outcome.Stdout), "hello-supervise") {
		t.Fatalf("stdout = %q", outcome.Stdout)
	}
	if !outcome.Proof.Proven || outcome.Proof.OSMechanism != proc.Mechanism() {
		t.Fatalf("proof = %+v", outcome.Proof)
	}
	if outcome.Pid <= 0 || outcome.Proof.Pid != outcome.Pid {
		t.Fatalf("pid = %d proof pid = %d", outcome.Pid, outcome.Proof.Pid)
	}
}

func TestRunReportsExitErrorButStillProvesStop(t *testing.T) {
	path, args := exitCommand("3")
	outcome, err := Run(context.Background(), Plan{Command: Command{Path: path, Args: args, StopGrace: 5 * time.Second}})
	if err != nil {
		t.Fatalf("supervision error: %v", err)
	}
	if outcome.ExitErr == nil {
		t.Fatal("non-zero exit was not reported")
	}
	if !outcome.Proof.Proven {
		t.Fatal("stop proof missing after non-zero exit")
	}
}

func TestRunStopsChildOnCancellation(t *testing.T) {
	path, args := sleepCommand()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan int, 1)
	done := make(chan struct{})
	var outcome Outcome
	var runErr error
	go func() {
		defer close(done)
		outcome, runErr = Run(ctx, Plan{
			Command: Command{Path: path, Args: args, StopGrace: 5 * time.Second},
			OnStarted: func(_ context.Context, handle *Handle) error {
				started <- handle.Pid()
				return nil
			},
		})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("child never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("cancelled run did not stop")
	}
	if runErr != nil {
		t.Fatalf("supervision error: %v", runErr)
	}
	if !outcome.Proof.Proven {
		t.Fatal("cancelled run lacks stop proof")
	}
}

func TestRunInvokesStartedHookAndRecordsReceipt(t *testing.T) {
	path, args := echoCommand()
	var (
		mu      sync.Mutex
		started int
		proof   proc.StopProof
	)
	receipt := receiptFunc(func(_ context.Context, recorded proc.StopProof) error {
		mu.Lock()
		proof = recorded
		mu.Unlock()
		return nil
	})
	outcome, err := Run(context.Background(), Plan{
		Command: Command{Path: path, Args: args, StopGrace: 5 * time.Second},
		OnStarted: func(_ context.Context, handle *Handle) error {
			mu.Lock()
			started = handle.Pid()
			mu.Unlock()
			return nil
		},
		Receipt: receipt,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if started != outcome.Pid {
		t.Fatalf("started pid = %d, outcome pid = %d", started, outcome.Pid)
	}
	if !proof.Proven || proof.OSMechanism == "" {
		t.Fatalf("recorded proof = %+v", proof)
	}
}

func TestRunReportsReceiptFailure(t *testing.T) {
	path, args := echoCommand()
	expected := errors.New("receipt unavailable")
	_, err := Run(context.Background(), Plan{
		Command: Command{Path: path, Args: args, StopGrace: 5 * time.Second},
		Receipt: receiptFunc(func(context.Context, proc.StopProof) error { return expected }),
	})
	if !errors.Is(err, expected) {
		t.Fatalf("run error = %v, want receipt failure", err)
	}
}

func TestRunStreamsToSinkInsteadOfCapture(t *testing.T) {
	path, args := echoCommand()
	var lines []string
	var mu sync.Mutex
	sink := SinkFunc(func(_ context.Context, reader io.Reader) error {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			mu.Lock()
			lines = append(lines, scanner.Text())
			mu.Unlock()
		}
		return scanner.Err()
	})
	outcome, err := Run(context.Background(), Plan{Command: Command{
		Path: path, Args: args, Stream: true, Stdout: sink, StopGrace: 5 * time.Second,
	}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(outcome.Stdout) != 0 {
		t.Fatalf("sink run captured stdout = %q", outcome.Stdout)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 || !strings.Contains(strings.Join(lines, "\n"), "hello-supervise") {
		t.Fatalf("sink lines = %v", lines)
	}
}

func TestRunCopiesReaderStdinToPrivateFile(t *testing.T) {
	path, args := stdinEchoCommand()
	outcome, err := Run(context.Background(), Plan{Command: Command{
		Path: path, Args: args, Stdin: strings.NewReader("hello-stdin\n"), Stream: true, StopGrace: 5 * time.Second,
	}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if outcome.ExitErr != nil {
		t.Fatalf("exit: %v", outcome.ExitErr)
	}
	if !strings.Contains(string(outcome.Stdout), "hello-stdin") {
		t.Fatalf("stdout = %q", outcome.Stdout)
	}
}

func TestRunRejectsEmptyPath(t *testing.T) {
	if _, err := Run(context.Background(), Plan{}); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestBuildEnvStripsAmbientVCSAndAppliesReadonlyPolicy(t *testing.T) {
	base := []string{
		"GH_TOKEN=secret", "GITHUB_TOKEN=secret", "AZURE_DEVOPS_EXT_PAT=secret",
		"GIT_ASKPASS=helper", "SSH_ASKPASS=helper", "SYMMETRY_GDD_GITHUB_TOKEN=secret",
		"PWD=/live/wt", "OLDPWD=/live/wt", "GIT_DIR=/live/wt/.git",
		"FOO=/live/wt/file", "KEEP=yes",
	}
	env, err := BuildEnv(base, EnvPolicy{AccessMode: "readonly", LiveWorktreeDir: "/live/wt", ExecDir: "/snapshot"})
	if err != nil {
		t.Fatalf("build env: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "AZURE_DEVOPS_EXT_PAT=", "GIT_ASKPASS=", "SSH_ASKPASS=", "SYMMETRY_GDD_GITHUB_TOKEN=", "OLDPWD=", "GIT_DIR=", "/live/wt"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("environment leaked %q: %v", forbidden, env)
		}
	}
	if !strings.Contains(joined, "PWD=/snapshot") || !strings.Contains(joined, "SYMMETRY_READONLY=1") || !strings.Contains(joined, "KEEP=yes") {
		t.Fatalf("readonly environment missing expected entries: %v", env)
	}
	// Empty LiveWorktreeDir in readonly mode must not drop unrelated entries containing ".".
	dotEnv, err := BuildEnv([]string{"PATH=/usr/bin", "VERSION=1.2.3"}, EnvPolicy{AccessMode: "readonly", ExecDir: "/snapshot"})
	if err != nil {
		t.Fatalf("build readonly env without live dir: %v", err)
	}
	if !strings.Contains(strings.Join(dotEnv, "\n"), "VERSION=1.2.3") {
		t.Fatalf("empty LiveWorktreeDir stripped unrelated dotted value: %v", dotEnv)
	}
	// PreserveAmbientVCS retains explicitly pinned publication credentials.
	pubEnv, err := BuildEnv([]string{"PATH=/usr/bin", "GH_TOKEN=pinned-tok", "=C:=C:\\foo"}, EnvPolicy{PreserveAmbientVCS: true})
	if err != nil {
		t.Fatalf("build pub env: %v", err)
	}
	if !strings.Contains(strings.Join(pubEnv, "\n"), "GH_TOKEN=pinned-tok") {
		t.Fatalf("PreserveAmbientVCS dropped pinned GH_TOKEN: %v", pubEnv)
	}
	if _, err := BuildEnv(base, EnvPolicy{CredentialSource: harness.TeamCredential}); err == nil {
		t.Fatal("team credential without a secret was accepted")
	}
}

func TestBuildEnvKeepsInstanceLocalOAuthWithoutVCSAmbient(t *testing.T) {
	secret, err := harness.NewTeamSecret("OPENAI_API_KEY", "team-secret")
	if err != nil {
		t.Fatalf("team secret: %v", err)
	}
	env, err := BuildEnv([]string{"GH_TOKEN=ambient", "OPENAI_API_KEY=personal", "HOME=/home/person"}, EnvPolicy{
		CredentialSource: harness.TeamCredential,
		TeamSecret:       &secret,
		RunHome:          "/run/home",
		Extra:            []string{"EXTRA=1"},
	})
	if err != nil {
		t.Fatalf("build env: %v", err)
	}
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "GH_TOKEN=ambient") || strings.Contains(joined, "OPENAI_API_KEY=personal") || strings.Contains(joined, "HOME=/home/person") {
		t.Fatalf("team env leaked ambient credentials: %v", env)
	}
	if !strings.Contains(joined, "OPENAI_API_KEY=team-secret") || !strings.Contains(joined, "HOME=/run/home") || !strings.Contains(joined, "EXTRA=1") {
		t.Fatalf("team env missing expected entries: %v", env)
	}
}

type receiptFunc func(context.Context, proc.StopProof) error

func (fn receiptFunc) RecordStop(ctx context.Context, proof proc.StopProof) error {
	return fn(ctx, proof)
}

func TestRunStopsChildWhenStartedHookFails(t *testing.T) {
	path, args := sleepCommand()
	hookErr := errors.New("hook rejected")
	outcome, err := Run(context.Background(), Plan{
		Command: Command{Path: path, Args: args, StopGrace: 5 * time.Second},
		OnStarted: func(context.Context, *Handle) error {
			return hookErr
		},
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("run error = %v, want hook failure", err)
	}
	if !outcome.Proof.Proven {
		t.Fatal("failed start hook skipped stop proof")
	}
}

// Work derived from a drained stream (the turn bridge spawns approval waits from
// the child's stdout) must stop when Run returns, including a start-hook failure
// that never reaches the child's turn-ready handshake, and when ctx cancels.
// The sink context therefore may ignore ctx for pipe draining but must never
// outlive the run itself.
func TestRunCancelsStreamDerivedWork(t *testing.T) {
	deriveWork := func(released chan struct{}) SinkFunc {
		var once sync.Once
		return func(ctx context.Context, reader io.Reader) error {
			_, err := io.Copy(io.Discard, reader)
			once.Do(func() {
				go func() {
					<-ctx.Done()
					close(released)
				}()
			})
			return err
		}
	}
	assertReleased := func(t *testing.T, released <-chan struct{}) {
		t.Helper()
		select {
		case <-released:
		case <-time.After(10 * time.Second):
			t.Fatal("stream-derived work leaked past Run")
		}
	}

	t.Run("start hook failure", func(t *testing.T) {
		path, args := echoCommand()
		hookErr := errors.New("hook rejected")
		released := make(chan struct{})
		_, err := Run(context.Background(), Plan{
			Command:   Command{Path: path, Args: args, Stream: true, Stdout: deriveWork(released), StopGrace: 5 * time.Second},
			OnStarted: func(context.Context, *Handle) error { return hookErr },
		})
		if !errors.Is(err, hookErr) {
			t.Fatalf("run error = %v, want the start hook failure", err)
		}
		assertReleased(t, released)
	})

	t.Run("cancellation", func(t *testing.T) {
		path, args := sleepCommand()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := make(chan struct{}, 1)
		released := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := Run(ctx, Plan{
				Command: Command{Path: path, Args: args, Stream: true, Stdout: deriveWork(released), StopGrace: 5 * time.Second},
				OnStarted: func(context.Context, *Handle) error {
					started <- struct{}{}
					return nil
				},
			})
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("supervised run never started")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("cancelled streamed run error = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("cancelled streamed run did not settle")
		}
		assertReleased(t, released)
	})
}

func TestRunAcceptsTypedNilFileStdinAndSettlesDrainsOnCancel(t *testing.T) {
	var typedNil *os.File
	path, args := echoCommand()
	outcome, err := Run(context.Background(), Plan{Command: Command{
		Path: path, Args: args, Stdin: typedNil, Stream: true, StopGrace: 5 * time.Second,
	}})
	if err != nil {
		t.Fatalf("typed nil *os.File stdin failed: %v", err)
	}
	if !strings.Contains(string(outcome.Stdout), "hello-supervise") {
		t.Fatalf("stdout = %q", outcome.Stdout)
	}

	sleepPath, sleepArgs := sleepCommand()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 1)
	done := make(chan struct{})
	var cancelErr error
	var cancelOutcome Outcome
	go func() {
		defer close(done)
		cancelOutcome, cancelErr = Run(ctx, Plan{
			Command: Command{Path: sleepPath, Args: sleepArgs, Stream: true, StopGrace: 5 * time.Second},
			OnStarted: func(context.Context, *Handle) error {
				started <- struct{}{}
				return nil
			},
		})
	}()
	<-started
	cancel()
	<-done
	if cancelErr != nil {
		t.Fatalf("cancelled streamed run returned supervision error: %v", cancelErr)
	}
	if !cancelOutcome.Proof.Proven {
		t.Fatal("cancelled streamed run lacked stop proof")
	}
}

func TestRunStartFailureHasNoProof(t *testing.T) {
	outcome, err := Run(context.Background(), Plan{Command: Command{Path: "definitely-not-a-real-executable", StopGrace: time.Second}})
	if err == nil {
		t.Fatal("missing executable started")
	}
	if outcome.Pid != 0 || outcome.Proof.Proven {
		t.Fatalf("start failure outcome = %+v", outcome)
	}
}

// A child blocked reading stdin must receive EOF from the caller's write end
// before the supervisor proves the tree gone; otherwise a graceful stop can
// never let it exit and the pipe stays open for the whole stop proof.
func TestRunClosesStdinBeforeProvingStopOnStartedHookFailure(t *testing.T) {
	path, args := stdinEchoCommand()
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	var closes atomic.Int32
	hookErr := errors.New("hook rejected")
	outcome, runErr := Run(context.Background(), Plan{
		Command: Command{Path: path, Args: args, Stdin: readEnd, Stream: true, StopGrace: 5 * time.Second},
		CloseStdin: func() {
			if closes.Add(1) == 1 {
				_ = writeEnd.Close()
			}
		},
		OnStarted: func(context.Context, *Handle) error {
			return hookErr
		},
	})
	if !errors.Is(runErr, hookErr) {
		t.Fatalf("run error = %v, want hook failure", runErr)
	}
	if got := closes.Load(); got != 1 {
		t.Fatalf("stdin close hook ran %d times, want exactly once", got)
	}
	if !outcome.Proof.Proven {
		t.Fatal("stdin close hook path skipped stop proof")
	}
}

// waitOrCancel abandons its tree-wait goroutine on cancellation; the channel it
// returns must settle once the stop proof lands instead of leaking the goroutine.
func TestWaitOrCancelDrainsAfterProvenStop(t *testing.T) {
	path, args := sleepCommand()
	tree, err := proc.StartTree(proc.Spec{Path: path, Args: args})
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	type waitResult struct {
		ch  <-chan error
		err error
	}
	results := make(chan waitResult, 1)
	go func() {
		ch, waitErr := waitOrCancel(ctx, tree, false)
		results <- waitResult{ch: ch, err: waitErr}
	}()
	// waitOrCancel only returns early on cancellation, so cancel from here.
	time.Sleep(50 * time.Millisecond)
	cancel()
	got := <-results
	if got.err != nil {
		t.Fatalf("waitOrCancel error = %v", got.err)
	}
	if got.ch == nil {
		t.Fatal("cancelled wait returned no pending channel to drain")
	}
	if _, err := proveStopped(context.Background(), tree, 5*time.Second); err != nil {
		t.Fatalf("prove stopped: %v", err)
	}
	if err := settleWait(context.Background(), got.ch, 5*time.Second); err != nil {
		t.Fatalf("pending wait channel did not settle after the stop proof: %v", err)
	}
}

func TestSettleWaitReportsUnsettledWait(t *testing.T) {
	pending := make(chan error, 1)
	if err := settleWait(context.Background(), pending, 20*time.Millisecond); err == nil {
		t.Fatal("unsettled wait channel was reported as joined")
	}
	if err := settleWait(context.Background(), nil, time.Millisecond); err != nil {
		t.Fatalf("nil wait channel reported an error: %v", err)
	}
}

// A team secret never upgrades an instance-local credential source: the
// combination fails closed instead of silently switching credential origin.
func TestBuildEnvRejectsTeamSecretOnInstanceLocalSource(t *testing.T) {
	secret, err := harness.NewTeamSecret("OPENAI_API_KEY", "team-secret")
	if err != nil {
		t.Fatalf("team secret: %v", err)
	}
	for name, policy := range map[string]EnvPolicy{
		"explicit_instance_local":  {CredentialSource: harness.InstanceLocal, TeamSecret: &secret, RunHome: "/run/home"},
		"defaulted_instance_local": {TeamSecret: &secret, RunHome: "/run/home"},
	} {
		if _, err := BuildEnv([]string{"PATH=/usr/bin"}, policy); !errors.Is(err, harness.ErrCredentialSource) {
			t.Fatalf("%s: error = %v, want ErrCredentialSource", name, err)
		}
	}
	env, err := BuildEnv([]string{"PATH=/usr/bin"}, EnvPolicy{})
	if err != nil {
		t.Fatalf("default instance-local env: %v", err)
	}
	if !strings.Contains(strings.Join(env, "\n"), "PATH=/usr/bin") {
		t.Fatalf("default instance-local env dropped base entries: %v", env)
	}
}
