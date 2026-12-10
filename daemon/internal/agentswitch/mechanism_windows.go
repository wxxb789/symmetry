//go:build windows

package agentswitch

func osMechanism() string { return "windows_job_object" }
