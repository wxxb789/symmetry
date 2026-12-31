package control_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

func TestNewRequiresHTTPSOutsideLoopback(t *testing.T) {
	t.Parallel()
	for url, allowed := range map[string]bool{
		"https://control.example":    true,
		"http://127.0.0.1:4000":      true,
		"http://[::1]:4000":          true,
		"http://localhost:4000":      true,
		"http://control.example":     false,
		"http://10.0.0.1":            false,
		"ftp://127.0.0.1":            false,
		"ws://localhost":             false,
		"control.example":            false,
		"http://localhost.evil.test": false,
	} {
		if _, err := control.New(url); (err == nil) != allowed {
			t.Errorf("New(%q) err = %v, want allowed=%v", url, err, allowed)
		}
	}
}
