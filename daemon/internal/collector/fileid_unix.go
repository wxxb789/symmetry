//go:build linux || darwin

package collector

import (
	"fmt"
	"os"
	"syscall"
)

func sourceFileID(_ *os.File, info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}
