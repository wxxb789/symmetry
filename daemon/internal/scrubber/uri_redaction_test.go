package scrubber_test

import (
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
)

func TestURIUserinfoIsRedactedWhole(t *testing.T) {
	t.Parallel()
	longScheme := "a" + strings.Repeat("9", 64)
	cases := map[string]struct{ text, want string }{
		"query and hash before @":    {"url=https://deploy:pass?q=1#frag@example.test/repo end", "url=" + uriCred + " end"},
		"semicolon before and after": {"url=https://deploy:pa;ss@example.test/repo;next end", "url=" + uriCred + ";next end"},
		"long letter-led scheme":     {"url=" + longScheme + "://user:pass@host/path end", "url=" + uriCred + " end"},
	}
	// Scheme-class bytes that are not letters are not part of the scheme.
	for _, prefix := range []string{"+", "-", ".", "++", "--", "..", "9"} {
		cases["prefix "+prefix] = struct{ text, want string }{
			prefix + "https://user:secret@host/path end", prefix + uriCred + " end",
		}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertEverySplit(t, nil, tc.text, tc.want, scrubber.ScrubStats{RedactedCount: 1})
		})
	}
}

func TestOrdinaryURLsAndProsePassUnchanged(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"plain prose":               "hello world",
		"URL":                       "see https://example.test/docs for info",
		"URL with a port":           "see http://127.0.0.1:4000/health for info",
		"user without password":     "clone ssh://git@example.test/repo.git now",
		"email address":             "mail user@example.test or a:b@c today",
		"long scheme without ://":   "prefix a" + strings.Repeat("5", 100) + " SAFE",
		"trailing partial starter":  "ratio 3:1 and sk",
		"trailing scheme separator": "note:/",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertEverySplit(t, nil, text, text, scrubber.ScrubStats{})
		})
	}
}
