//go:build !windows

package harness

import (
	"os"
)

func executableSuffixes() []string { return []string{".sh"} }

func executableFile(info os.FileInfo) bool { return info.Mode().Perm()&0o111 != 0 }
