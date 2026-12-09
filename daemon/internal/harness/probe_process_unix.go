//go:build !windows

package harness

import (
	"os"
	"os/exec"
	"syscall"
)

type probeProcess struct {
	command *exec.Cmd
}

func startProbeProcess(command *exec.Cmd) (*probeProcess, error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, err
	}
	return &probeProcess{command: command}, nil
}

// terminate signals the whole probe process group, not just the root.
func (p *probeProcess) terminate() {
	if p == nil || p.command == nil || p.command.Process == nil {
		return
	}
	_ = syscall.Kill(-p.command.Process.Pid, syscall.SIGKILL)
	_ = p.command.Process.Kill()
}

func (p *probeProcess) close() {}

func executableSuffixes() []string { return []string{".sh"} }

func executableFile(info os.FileInfo) bool { return info.Mode().Perm()&0o111 != 0 }
