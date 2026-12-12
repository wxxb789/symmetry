//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package main

import "syscall"

// childProcessGroup puts every managed child in its own process group, so a terminal Ctrl-C or
// SIGINT reaches only the supervisor instead of hitting PostgreSQL and the BEAM simultaneously.
func childProcessGroup() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
