//go:build !linux

package main

import "time"

// reapOrphans is a no-op off Linux; the image is Linux-only and the POSIX reaper needs wait4.
func reapOrphans(time.Duration) {}
