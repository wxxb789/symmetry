//go:build windows

package harness

import (
	"os"
	"path/filepath"
	"strings"
)

func executableSuffixes() []string {
	var suffixes []string
	for _, entry := range strings.Split(os.Getenv("PATHEXT"), ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		suffixes = append(suffixes, strings.ToLower(entry))
	}
	if len(suffixes) == 0 {
		suffixes = []string{".com", ".exe", ".bat", ".cmd"}
	}
	return suffixes
}

func executableFile(info os.FileInfo) bool {
	return !info.IsDir() && filepath.Ext(info.Name()) != ".ps1"
}
