//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package main

import "syscall"

// childProcessGroup leaves process grouping to the host; the solo image itself is Linux-only.
func childProcessGroup() *syscall.SysProcAttr {
	return nil
}
