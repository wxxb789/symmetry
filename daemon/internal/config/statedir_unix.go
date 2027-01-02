//go:build !windows

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	stateDirMode = 0o700
	maxSymlinks  = 40
)

// privateDir applies the ancestor rule of OpenSSH StrictModes and sudo to dir:
// no other user may be able to replace any directory on the way to it.
func privateDir(dir string, create bool) error {
	if filepath.Dir(dir) == dir {
		return fmt.Errorf("state directory %s is the filesystem root; set SYMMETRY_STATE_DB to a file in a private directory", dir)
	}

	// Nothing is created before the existing part of the path is proven safe.
	existing := filepath.Dir(dir)
	var missing []string
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(existing) == existing {
			return fmt.Errorf("inspect state directory ancestor: %w", err)
		}
		missing = append([]string{existing}, missing...)
		existing = filepath.Dir(existing)
	}
	if err := checkAncestors(existing); err != nil {
		return err
	}

	if create {
		for _, path := range append(missing, dir) {
			if err := mkdirPrivate(path); err != nil {
				return err
			}
		}
		// Another user may have won the race to create a component under a
		// sticky directory, so the finished chain is checked again. No test
		// covers this recheck: there is no seam to lose the race on purpose.
		if err := checkAncestors(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	return checkStateDir(dir)
}

func mkdirPrivate(path string) error {
	err := os.Mkdir(path, stateDirMode)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	// The umask may have removed owner bits.
	if err := os.Chmod(path, stateDirMode); err != nil {
		return fmt.Errorf("restrict state directory: %w", err)
	}
	return nil
}

// checkAncestors resolves the absolute path one component at a time, as the
// kernel will, and checks every directory and symlink it passes through. Checking
// only the fully resolved chain would miss who can retarget a link on the way.
func checkAncestors(path string) error {
	euid := os.Geteuid()
	current := string(filepath.Separator)
	pending := strings.Split(path, current)
	for links := 0; ; {
		info, stat, err := lstatOwner(current)
		if err != nil {
			return err
		}
		if err := checkAncestor(current, info.Mode(), int(stat.Uid), euid); err != nil {
			return err
		}
		// Advance to the next component that is a directory rather than a link.
		for {
			if len(pending) == 0 {
				return nil
			}
			name := pending[0]
			pending = pending[1:]
			if name == "" || name == "." {
				continue
			}
			next := filepath.Join(current, name)
			info, stat, err := lstatOwner(next)
			if err != nil {
				return err
			}
			if info.Mode()&fs.ModeSymlink == 0 {
				current = next
				break
			}
			if uid := int(stat.Uid); uid != 0 && uid != euid {
				return fmt.Errorf("state directory ancestor %s is a symlink owned by uid %d, not root or uid %d; remove it %s",
					next, stat.Uid, euid, privateStateHint)
			}
			if links++; links > maxSymlinks {
				return fmt.Errorf("state directory ancestor %s: too many symlinks; remove the loop %s", next, privateStateHint)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return fmt.Errorf("resolve state directory ancestor: %w", err)
			}
			if filepath.IsAbs(target) {
				current = string(filepath.Separator)
			}
			pending = append(strings.Split(target, string(filepath.Separator)), pending...)
			break
		}
	}
}

// checkAncestor decides whether one resolved ancestor is trustworthy. The
// sticky bit stops other users renaming entries they do not own, which is what
// makes /tmp acceptable.
func checkAncestor(path string, mode fs.FileMode, uid, euid int) error {
	if !mode.IsDir() {
		return fmt.Errorf("state directory ancestor %s is not a directory; remove it %s", path, privateStateHint)
	}
	if uid != 0 && uid != euid {
		return fmt.Errorf("state directory ancestor %s is owned by uid %d, not root or uid %d; run chown %d %s %s",
			path, uid, euid, euid, path, privateStateHint)
	}
	if mode.Perm()&0o022 != 0 && mode&fs.ModeSticky == 0 {
		return fmt.Errorf("state directory ancestor %s is group- or other-writable without the sticky bit (%04o); run chmod go-w %s %s",
			path, mode.Perm(), path, privateStateHint)
	}
	return nil
}

// checkStateDir proves dir is a private directory of this user. It drops other
// users' read and search access, but never adopts a directory they can write.
func checkStateDir(dir string) error {
	info, stat, err := lstatOwner(dir)
	if err != nil {
		return err
	}
	tighten, err := judgeStateDir(dir, info.Mode(), int(stat.Uid), os.Geteuid())
	if err != nil || !tighten {
		return err
	}
	if err := os.Chmod(dir, stateDirMode); err != nil {
		return fmt.Errorf("state directory %s has mode %04o and cannot be restricted; run chmod 0700 %s %s: %w",
			dir, info.Mode().Perm(), dir, privateStateHint, err)
	}
	after, stat, err := lstatOwner(dir)
	if err != nil {
		return err
	}
	tighten, err = judgeStateDir(dir, after.Mode(), int(stat.Uid), os.Geteuid())
	if err != nil {
		return err
	}
	if tighten || !os.SameFile(info, after) {
		return fmt.Errorf("state directory %s did not stay private after chmod 0700 (mode %04o); choose another filesystem %s",
			dir, after.Mode().Perm(), privateStateHint)
	}
	return nil
}

// judgeStateDir decides what to do with the state directory itself: refuse it,
// tighten its mode, or accept it.
func judgeStateDir(dir string, mode fs.FileMode, uid, euid int) (tighten bool, err error) {
	switch {
	case mode&fs.ModeSymlink != 0:
		return false, fmt.Errorf("state directory %s is a symlink; point SYMMETRY_STATE_DB or XDG_STATE_HOME at the real directory", dir)
	case !mode.IsDir():
		return false, fmt.Errorf("state directory %s is not a directory; remove it %s", dir, privateStateHint)
	case uid != euid:
		return false, fmt.Errorf("state directory %s is owned by uid %d, not uid %d; run chown %d %s %s",
			dir, uid, euid, euid, dir, privateStateHint)
	case mode&fs.ModeSticky != 0 && mode.Perm()&0o022 != 0:
		// Narrowing a shared directory such as /tmp would break its other users.
		return false, fmt.Errorf("state directory %s is a shared sticky directory (%04o); set SYMMETRY_STATE_DB to a file in a private directory",
			dir, mode.Perm())
	case mode.Perm()&0o022 != 0:
		return false, fmt.Errorf("state directory %s is group- or other-writable (%04o), so its contents cannot be trusted; remove any file you did not create and run chmod 0700 %s %s",
			dir, mode.Perm(), dir, privateStateHint)
	}
	return mode.Perm()&0o077 != 0, nil
}

// checkStateEntries refuses a planted entry among those the daemon opens beside
// the database. Another user who could once write the directory can have left a
// link or an entry of their own there, and narrowing the directory keeps it.
// Other names are ignored: the directory may hold the user's own files.
func checkStateEntries(statePath string) error {
	dir, database := filepath.Split(statePath)
	euid := os.Geteuid()
	for _, name := range stateEntries(database) {
		path := filepath.Join(dir, name)
		info, stat, err := lstatOwner(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		links := 1
		if databaseFile(database, name) && info.Mode().IsRegular() {
			links = int(stat.Nlink)
		}
		if err := judgeStateEntry(path, info.Mode(), int(stat.Uid), euid, links); err != nil {
			return err
		}
	}
	return nil
}

// judgeStateEntry decides whether one entry of the state directory is this
// user's. links is the hard-link count of a database file, and 1 otherwise.
func judgeStateEntry(path string, mode fs.FileMode, uid, euid, links int) error {
	switch {
	case mode&fs.ModeSymlink != 0:
		return fmt.Errorf("state directory entry %s is a symlink; remove it %s", path, privateStateHint)
	case uid != euid:
		return fmt.Errorf("state directory entry %s is owned by uid %d, not uid %d; remove it %s", path, uid, euid, privateStateHint)
	case links > 1:
		// Without protected hardlinks (macOS, or Linux with it disabled) another
		// user can link one of this user's files in, and the owner check passes.
		return fmt.Errorf("state directory entry %s has %d hard links, so it may be another file of yours; remove it %s", path, links, privateStateHint)
	}
	return nil
}

func lstatOwner(path string) (fs.FileInfo, *syscall.Stat_t, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect state directory: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, nil, fmt.Errorf("inspect state directory: %s has no owner information", path)
	}
	return info, stat, nil
}
