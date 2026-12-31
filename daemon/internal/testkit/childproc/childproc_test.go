package childproc_test

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

func TestInstalledChildSelectsItsScriptByArguments(t *testing.T) {
	t.Parallel()
	path := childproc.Install(t, t.TempDir(), "cli", childproc.Script{
		Stdout:   "default",
		Commands: map[string]childproc.Script{"--version": {Stdout: "1.0", Exit: 3}},
	})
	for _, test := range []struct {
		arg    string
		stdout string
		exit   int
	}{
		{arg: "run", stdout: "default"},
		{arg: "--version", stdout: "1.0", exit: 3},
	} {
		out, err := exec.Command(path, test.arg).Output()
		exit := 0
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			exit = exited.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if string(out) != test.stdout || exit != test.exit {
			t.Errorf("%s: got %q exit %d, want %q exit %d", test.arg, out, exit, test.stdout, test.exit)
		}
	}
}

func TestGrandchildOutlivesItsParentAndReportsItsPid(t *testing.T) {
	t.Parallel()
	argv := childproc.Argv(t, childproc.Script{Grandchild: &childproc.Script{Hang: true}})
	// A file, unlike a pipe, lets Wait return while the grandchild still runs.
	output, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	command := exec.Command(argv[0], argv[1:]...)
	command.Stdout = output
	if err := command.Run(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(raw), "grandchild ")))
	if err != nil {
		t.Fatalf("stdout %q: %v", raw, err)
	}
	grandchild, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := grandchild.Kill(); err != nil {
		t.Fatalf("grandchild was not running: %v", err)
	}
	// Windows releases the executable and the output file only once it has exited.
	if _, err := grandchild.Wait(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Logf("wait for grandchild: %v", err)
	}
}
