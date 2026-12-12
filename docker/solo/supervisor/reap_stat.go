package main

import (
	"bytes"
	"strconv"
)

// isZombieChildStat parses a Linux /proc/<pid>/stat line (handling comm names containing spaces or
// ')') and reports whether the process is a zombie ('Z') whose parent PID equals selfPID.
func isZombieChildStat(raw []byte, selfPID int) bool {
	rparen := bytes.LastIndexByte(raw, ')')
	if rparen < 0 || rparen+2 >= len(raw) {
		return false
	}
	fields := bytes.Fields(raw[rparen+1:])
	if len(fields) < 2 || len(fields[0]) != 1 || fields[0][0] != 'Z' {
		return false
	}
	ppid, err := strconv.Atoi(string(fields[1]))
	return err == nil && ppid == selfPID
}
