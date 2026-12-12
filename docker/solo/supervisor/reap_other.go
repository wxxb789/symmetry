//go:build !linux

package main

import "time"

// startOrphanReaper is a no-op off Linux; the image is Linux-only.
func startOrphanReaper(...int) func() { return func() {} }

// reapOrphans is a no-op off Linux; the image is Linux-only and the POSIX reaper needs wait4.
func reapOrphans(time.Duration) {}
