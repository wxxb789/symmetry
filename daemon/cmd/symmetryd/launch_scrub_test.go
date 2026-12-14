package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

const launchScrubSecretEnv = "SYMMETRY_TEST_LAUNCH_SPLIT_SECRET"

// TestLaunchScrubHelperProcess is the child half of the split-secret test. It
// writes one registered credential in two separate stdout/stderr writes
// separated by a sleep, so the daemon-side streaming scrubber must hold the
// first half across read boundaries.
func TestLaunchScrubHelperProcess(t *testing.T) {
	secret := os.Getenv(launchScrubSecretEnv)
	if secret == "" {
		t.Skip("helper process only")
	}
	split := len(secret) / 2
	writeSplit := func(file *os.File, prefix string) {
		_, _ = file.WriteString(prefix + secret[:split])
		time.Sleep(50 * time.Millisecond)
		_, _ = file.WriteString(secret[split:] + "-tail\n")
	}
	writeSplit(os.Stdout, "stdout-before-")
	writeSplit(os.Stderr, "stderr-before-")
	os.Exit(0)
}

func TestLaunchScrubsCredentialSplitAcrossChildWrites(t *testing.T) {
	// No token-shaped prefix: only the exact registered credential can match.
	secret := "kq3m9x2p7v4n8b1c6z5"
	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register([]string{secret}); err != nil {
		t.Fatalf("register secret: %v", err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestLaunchScrubHelperProcess$")
	command.Env = append(os.Environ(), launchScrubSecretEnv+"="+secret)
	stdoutPipe, err := command.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderrPipe, err := command.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := command.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	var stdout, stderr bytes.Buffer
	var readers sync.WaitGroup
	readers.Add(2)
	sinkErrs := make(chan error, 2)
	consume := func(pipe io.Reader, out *bytes.Buffer) {
		defer readers.Done()
		sink, err := newScrubbedSink(boundary, out)
		if err != nil {
			sinkErrs <- err
			return
		}
		sinkErrs <- sink.Consume(context.Background(), pipe)
	}
	go consume(stdoutPipe, &stdout)
	go consume(stderrPipe, &stderr)
	readers.Wait()
	close(sinkErrs)
	for err := range sinkErrs {
		if err != nil {
			t.Fatalf("consume child stream: %v", err)
		}
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}

	for name, output := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String()} {
		if strings.Contains(output, secret) {
			t.Fatalf("%s leaked the split credential: %q", name, output)
		}
		if strings.Contains(output, secret[:len(secret)/2]) || strings.Contains(output, secret[len(secret)/2:]) {
			t.Fatalf("%s leaked half of the split credential: %q", name, output)
		}
		if !strings.Contains(output, "[REDACTED:TEAM_CREDENTIAL]") {
			t.Fatalf("%s did not mark the redaction: %q", name, output)
		}
		if !strings.Contains(output, name+"-before-") {
			t.Fatalf("%s lost non-secret prefix bytes: %q", name, output)
		}
		if !strings.Contains(output, "-tail") {
			t.Fatalf("%s lost trailing bytes flushed on EOF: %q", name, output)
		}
	}
}
