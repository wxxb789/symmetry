//go:build !windows && !linux

package agentswitch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

func openAnchoredParentNoFollow(root *os.Root, rel string, create bool) (*os.Root, string, error) {
	parts := strings.Split(rel, "/")
	leaf := parts[len(parts)-1]
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, "", err
	}
	for _, seg := range parts[:len(parts)-1] {
		info, err := cur.Lstat(seg)
		if errors.Is(err, fs.ErrNotExist) && create {
			if mkErr := cur.Mkdir(seg, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				_ = cur.Close()
				return nil, "", mkErr
			}
			info, err = cur.Lstat(seg)
		}
		if err != nil {
			_ = cur.Close()
			return nil, "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			_ = cur.Close()
			return nil, "", fmt.Errorf("refusing to follow symlink or non-directory %q", seg)
		}
		next, err := cur.OpenRoot(seg)
		_ = cur.Close()
		if err != nil {
			return nil, "", err
		}
		cur = next
	}
	return cur, leaf, nil
}

func readRegularFileNoFollow(parentRoot *os.Root, leaf string) ([]byte, os.FileMode, bool, error) {
	info, err := parentRoot.Lstat(leaf)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("refusing to follow symlink or non-regular path %q", leaf)
	}
	raw, err := parentRoot.ReadFile(leaf)
	if err != nil {
		return nil, 0, false, err
	}
	return raw, info.Mode().Perm(), true, nil
}
