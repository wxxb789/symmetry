//go:build !windows

package config

import (
	"io/fs"
	"strings"
	"testing"
)

func TestStateDirDecisionRefusesForeignSymlinkedOrSharedDirectories(t *testing.T) {
	t.Parallel()
	const me, other = 1000, 1001
	for name, test := range map[string]struct {
		mode    fs.FileMode
		uid     int
		tighten bool
		refusal string
	}{
		"private":         {mode: fs.ModeDir | 0o700, uid: me},
		"readable":        {mode: fs.ModeDir | 0o755, uid: me, tighten: true},
		"group-writable":  {mode: fs.ModeDir | 0o775, uid: me, refusal: "(0775)"},
		"other-writable":  {mode: fs.ModeDir | 0o757, uid: me, refusal: "(0757)"},
		"another user":    {mode: fs.ModeDir | 0o700, uid: other, refusal: "owned by uid 1001"},
		"root's":          {mode: fs.ModeDir | 0o700, uid: 0, refusal: "owned by uid 0"},
		"symlink":         {mode: fs.ModeSymlink | 0o777, uid: me, refusal: "is a symlink"},
		"file":            {mode: 0o600, uid: me, refusal: "not a directory"},
		"sticky writable": {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: me, refusal: "shared sticky"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tighten, err := judgeStateDir("/x", test.mode, test.uid, me)
			if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
				t.Fatalf("err = %v, want %q", err, test.refusal)
			}
			if tighten != test.tighten {
				t.Fatalf("tighten = %v, want %v", tighten, test.tighten)
			}
		})
	}
}

func TestStateEntryDecisionRefusesLinksAndForeignEntries(t *testing.T) {
	t.Parallel()
	const me, other = 1000, 1001
	for name, test := range map[string]struct {
		mode    fs.FileMode
		uid     int
		links   int
		refusal string
	}{
		"own directory":            {mode: fs.ModeDir | 0o700, uid: me, links: 1},
		"own database":             {mode: 0o664, uid: me, links: 1},
		"own link":                 {mode: fs.ModeSymlink | 0o777, uid: me, links: 1, refusal: "is a symlink"},
		"another user's":           {mode: fs.ModeDir | 0o700, uid: other, links: 1, refusal: "owned by uid 1001"},
		"root's":                   {mode: 0o600, uid: 0, links: 1, refusal: "owned by uid 0"},
		"own hard-linked database": {mode: 0o600, uid: me, links: 2, refusal: "has 2 hard links"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := judgeStateEntry("/x/state.db", test.mode, test.uid, me, test.links)
			if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
				t.Fatalf("err = %v, want %q", err, test.refusal)
			}
		})
	}
}

func TestAncestorDecisionRefusesDirectoriesOthersCouldReplace(t *testing.T) {
	t.Parallel()
	const me, other = 1000, 1001
	for name, test := range map[string]struct {
		mode    fs.FileMode
		uid     int
		refusal string
	}{
		"root-owned":            {mode: fs.ModeDir | 0o755, uid: 0},
		"own":                   {mode: fs.ModeDir | 0o755, uid: me},
		"sticky shared":         {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 0},
		"another user's":        {mode: fs.ModeDir | 0o755, uid: other, refusal: "owned by uid 1001"},
		"another user's sticky": {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: other, refusal: "owned by uid 1001"},
		"group-writable":        {mode: fs.ModeDir | 0o775, uid: me, refusal: "(0775)"},
		"other-writable":        {mode: fs.ModeDir | 0o757, uid: 0, refusal: "(0757)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := checkAncestor("/x", test.mode, test.uid, me)
			if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
				t.Fatalf("err = %v, want %q", err, test.refusal)
			}
		})
	}
}
