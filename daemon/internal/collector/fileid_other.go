//go:build !windows && !linux && !darwin

package collector

import "os"

func sourceFileID(_ *os.File, _ os.FileInfo) string { return "" }
