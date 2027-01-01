package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
)

// fakeCLIDir is the only directory on PATH that holds harness binaries: a
// `codex`, a `claude` and an `omp` that are this test binary running a scripted
// agent.
var fakeCLIDir string

// TestMain isolates the package from the host once, so tests can run in
// parallel: PATH holds only git, the system directory and the fake harnesses,
// and no operator configuration reaches the code under test.
func TestMain(m *testing.M) {
	runFakeAgentIfChild()

	root, err := os.MkdirTemp("", "symmetryd-test-")
	if err != nil {
		panic(err)
	}
	fakeCLIDir = filepath.Join(root, "bin")
	installFakeCLIs(fakeCLIDir, "codex", "claude", "ccc", "omp")

	git, err := exec.LookPath("git")
	if err != nil {
		panic(err)
	}
	path := []string{fakeCLIDir, filepath.Dir(git)}
	if runtime.GOOS == "windows" {
		path = append(path, filepath.Join(os.Getenv("SystemRoot"), "System32"))
	} else {
		path = append(path, "/usr/bin", "/bin")
	}
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); strings.HasPrefix(key, "SYMMETRY_") {
			_ = os.Unsetenv(key)
		}
	}
	for key, value := range map[string]string{
		"PATH":                             strings.Join(path, string(os.PathListSeparator)),
		"GIT_CONFIG_NOSYSTEM":              "1",
		"GIT_CONFIG_GLOBAL":                os.DevNull,
		"SYMMETRY_DATA_DIR":                filepath.Join(root, "data"),
		"XDG_STATE_HOME":                   filepath.Join(root, "state"),
		secrets.EnvAllowPlaintextFileStore: "1",
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}

	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

// installFakeCLIs copies the running test binary; Windows cannot delete a hard
// link to a running image.
func installFakeCLIs(dir string, names ...string) {
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		panic(err)
	}
	for _, name := range names {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		target := filepath.Join(dir, name)
		if runtime.GOOS != "windows" && os.Link(self, target) == nil {
			continue
		}
		source, err := os.Open(self)
		if err != nil {
			panic(err)
		}
		output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE, 0o700)
		if err == nil {
			_, err = io.Copy(output, source)
			_ = output.Close()
		}
		_ = source.Close()
		if err != nil {
			panic(err)
		}
	}
}
