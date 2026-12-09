//go:build !windows

package harnesssync

import (
	"io/fs"
	"os"
)

func writeMixedConfigAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, existing bool) error {
	_ = existing
	return writeFileAtomically(root, relative, content, mode, false)
}
