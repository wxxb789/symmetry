//go:build windows

package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type probeProcess struct {
	command *exec.Cmd
	job     windows.Handle
}

func startProbeProcess(command *exec.Cmd) (*probeProcess, error) {
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	if err := command.Start(); err != nil {
		return nil, err
	}

	process := &probeProcess{command: command}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return process, nil
	}

	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)),
		uint32(unsafe.Sizeof(limits)),
	); err != nil {
		windows.CloseHandle(job)
		return process, nil
	}

	handle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		uint32(command.Process.Pid),
	)
	if err != nil {
		windows.CloseHandle(job)
		return process, nil
	}
	defer windows.CloseHandle(handle)

	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		windows.CloseHandle(job)
		return process, nil
	}
	process.job = job
	return process, nil
}

// terminate ends every process the probe spawned. A probe that could not be
// placed in a job object falls back to killing only the root.
func (p *probeProcess) terminate() {
	if p == nil {
		return
	}
	if p.job != 0 {
		_ = windows.TerminateJobObject(p.job, 1)
		return
	}
	if p.command != nil && p.command.Process != nil {
		_ = p.command.Process.Kill()
	}
}

// close releases the retained job; KILL_ON_JOB_CLOSE also reaps any descendant
// a probe leaked past the capture window.
func (p *probeProcess) close() {
	if p == nil || p.job == 0 {
		return
	}
	_ = windows.CloseHandle(p.job)
	p.job = 0
}

func executableSuffixes() []string {
	var suffixes []string
	for _, entry := range strings.Split(os.Getenv("PATHEXT"), ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		suffixes = append(suffixes, strings.ToLower(entry))
	}
	if len(suffixes) == 0 {
		suffixes = []string{".com", ".exe", ".bat", ".cmd"}
	}
	return suffixes
}

func executableFile(info os.FileInfo) bool {
	return !info.IsDir() && filepath.Ext(info.Name()) != ".ps1"
}
