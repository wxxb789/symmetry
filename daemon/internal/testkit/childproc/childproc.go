// Package childproc turns the running test binary into a scripted child process,
// so process supervision and CLI probing are tested against a real, portable
// executable without shell scripts. It is test infrastructure and must not be
// imported by production code.
//
// Importing the package is enough: its init runs the script and exits when the
// process was started as a child, before any test.
package childproc

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	marker  = "testkit-child"
	sidecar = ".testkit.json"
	// hangLimit stops a child that nothing killed from outliving the test run.
	hangLimit = 2 * time.Minute
)

// Script is what a child does, in field order.
type Script struct {
	// Commands replaces the whole script when the space-joined arguments of an
	// installed CLI match a key, for example "--version".
	Commands map[string]Script `json:",omitempty"`
	// IgnoreTerm makes the child ignore interrupt and SIGTERM.
	IgnoreTerm bool `json:",omitempty"`
	// Grandchild is started with the same stdout and stderr and left running; its
	// pid is printed as "grandchild <pid>".
	Grandchild *Script `json:",omitempty"`
	// Stdout and Stderr are written verbatim.
	Stdout string `json:",omitempty"`
	Stderr string `json:",omitempty"`
	// Fill writes this many further bytes of 'x' to stdout.
	Fill int `json:",omitempty"`
	// CatStdin copies stdin to stdout until EOF.
	CatStdin bool `json:",omitempty"`
	// Hang keeps the child alive until it is killed.
	Hang bool `json:",omitempty"`
	// Exit is the exit code.
	Exit int `json:",omitempty"`
}

// Argv returns a command line, including argv[0], that runs script.
func Argv(t testing.TB, script Script) []string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{executable, marker, encode(t, script)}
}

// Install places an executable called name in dir that runs script whatever its
// arguments, and returns its path.
func Install(t testing.TB, dir, name string, script Script) string {
	t.Helper()
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := place(source, path); err != nil {
		t.Fatalf("install %s: %v", name, err)
	}
	if err := os.WriteFile(path+sidecar, []byte(encode(t, script)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// InstallOnPath installs name in a new directory at the front of PATH. It uses
// t.Setenv, so the test cannot be parallel.
func InstallOnPath(t *testing.T, name string, script Script) string {
	t.Helper()
	dir := t.TempDir()
	path := Install(t, dir, name, script)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

// init runs the script and exits when this process was started as a child.
func init() {
	if len(os.Args) == 3 && os.Args[1] == marker {
		play([]byte(os.Args[2]), nil)
	}
	executable, err := os.Executable()
	if err != nil {
		return
	}
	if raw, err := os.ReadFile(executable + sidecar); err == nil {
		play(raw, os.Args[1:])
	}
}

func play(raw []byte, args []string) {
	var script Script
	if err := json.Unmarshal(raw, &script); err != nil {
		fail(err)
	}
	if override, ok := script.Commands[strings.Join(args, " ")]; ok {
		script = override
	}
	if script.IgnoreTerm {
		signal.Ignore(os.Interrupt, syscall.SIGTERM)
	}
	if script.Grandchild != nil {
		grandchild, err := json.Marshal(script.Grandchild)
		if err != nil {
			fail(err)
		}
		executable, err := os.Executable()
		if err != nil {
			fail(err)
		}
		command := exec.Command(executable, marker, string(grandchild))
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		if err := command.Start(); err != nil {
			fail(err)
		}
		fmt.Printf("grandchild %d\n", command.Process.Pid)
	}
	_, _ = io.WriteString(os.Stdout, script.Stdout)
	_, _ = io.WriteString(os.Stderr, script.Stderr)
	for chunk, left := strings.Repeat("x", 32<<10), script.Fill; left > 0; left -= len(chunk) {
		if _, err := io.WriteString(os.Stdout, chunk[:min(left, len(chunk))]); err != nil {
			break
		}
	}
	if script.CatStdin {
		_, _ = io.Copy(os.Stdout, os.Stdin)
	}
	if script.Hang {
		time.Sleep(hangLimit)
	}
	os.Exit(script.Exit)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "childproc:", err)
	os.Exit(125)
}

func encode(t testing.TB, script Script) string {
	t.Helper()
	raw, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// place hard-links the test binary where possible. Windows refuses to delete any
// link to a running image, which would break the parent's cleanup, so it copies.
func place(source, target string) error {
	if runtime.GOOS != "windows" && os.Link(source, target) == nil {
		return nil
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return err
	}
	return output.Close()
}
