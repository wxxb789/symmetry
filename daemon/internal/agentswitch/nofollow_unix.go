//go:build !windows && !linux

package agentswitch

import (
	"errors"
	"fmt"
	"os"
)

// Unsupported non-Linux/non-Windows Unix hosts fail closed rather than falling
// back to racy Lstat + OpenRoot/ReadFile (R3 New P1).
var errNoFollowUnsupported = errors.New("strict kernel no-follow relay import requires Linux or Windows")

func openAnchoredParentNoFollow(_ *os.Root, rel string, _ bool) (*os.Root, string, error) {
	return nil, "", fmt.Errorf("%w (path %q)", errNoFollowUnsupported, rel)
}

func openChildDirNoFollow(_ *os.Root, segment string, _ bool) (*os.Root, error) {
	return nil, fmt.Errorf("%w (dir %q)", errNoFollowUnsupported, segment)
}

func readRegularFileNoFollow(_ *os.Root, leaf string) ([]byte, os.FileMode, bool, error) {
	return nil, 0, false, fmt.Errorf("%w (file %q)", errNoFollowUnsupported, leaf)
}

func writeRegularFileNoFollow(_ *os.Root, leaf string, _ []byte, _ os.FileMode) error {
	return fmt.Errorf("%w (file %q)", errNoFollowUnsupported, leaf)
}
