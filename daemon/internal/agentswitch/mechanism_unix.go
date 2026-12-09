//go:build !windows

package agentswitch

func osMechanism() string { return "linux_process_group" }
