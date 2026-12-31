package collector

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// scopeTree is one checkout with an outside sibling.
func scopeTree(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "repo"), filepath.Join(base, "outside")
	for _, dir := range []string{filepath.Join(root, "sub"), outside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"repo/a.go", "repo/sub/b.go", "repo/.env.local", "outside/x.go"} {
		writeFile(t, filepath.Join(base, filepath.FromSlash(file)), "x")
	}
	return root, outside
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestAdHocToolResultsAreKeptOnlyWhenEveryTargetIsProvenInside(t *testing.T) {
	t.Parallel()
	root, outside := scopeTree(t)
	inside := ToolTarget{Path: "a.go"}
	two := []ToolTarget{inside, {Path: "sub/b.go"}}
	for name, tc := range map[string]struct {
		draft  TurnDraft
		origin Origin
		kept   bool
	}{
		"inside":                 {draft: TurnDraft{ToolTargets: two}, kept: true},
		"files without targets":  {draft: TurnDraft{FilesTouched: []string{"a.go"}}, kept: true},
		"no target":              {draft: TurnDraft{}},
		"one outside":            {draft: TurnDraft{ToolTargets: []ToolTarget{inside, {Path: filepath.Join(outside, "x.go")}}}},
		"blank target":           {draft: TurnDraft{ToolTargets: []ToolTarget{inside, {Path: " "}}}},
		"target overflow":        {draft: TurnDraft{ToolTargets: two, TargetOverflow: true}},
		"shell tool":             {draft: TurnDraft{ToolTargets: two, ToolClass: ToolClassShell}},
		"mcp tool":               {draft: TurnDraft{ToolTargets: two, ToolClass: ToolClassMCP}},
		"unnamed tool":           {draft: TurnDraft{ToolTargets: two, ToolName: "-"}},
		"managed run keeps body": {draft: TurnDraft{}, origin: OriginSymmetryRun, kept: true},
	} {
		draft := tc.draft
		draft.Role, draft.Content = RoleToolResult, "BODY"
		if draft.ToolClass == "" {
			draft.ToolClass = ToolClassFile
		}
		if draft.ToolName == "" {
			draft.ToolName = "Read"
		} else if draft.ToolName == "-" {
			draft.ToolName = ""
		}
		ref := SourceRef{CWD: root, WorktreeToplevel: root, Binding: Binding{Origin: OriginLocalAdhoc}}
		if tc.origin != "" {
			ref.Binding.Origin = tc.origin
		}
		turns, _, _ := build(t, ref, SourceCursor{}, ParseDelta{Turns: []TurnDraft{draft}}, identityScrubber{})
		want := OmittedAdHocScope
		if tc.kept {
			want = "BODY"
		}
		if turns[0].ContentText != want {
			t.Errorf("%s: content %q", name, turns[0].ContentText)
		}
		for _, file := range turns[0].FilesTouched {
			if strings.Contains(file, "outside") {
				t.Errorf("%s: unverified path uploaded: %s", name, file)
			}
		}
	}
}

func TestOmittedBodiesKeepOnlyTypedStatus(t *testing.T) {
	t.Parallel()
	for payload, want := range map[string]string{
		`{"exit_code":2,"output":"secret","status":"failed"}`: `{"exit_code":2}`,
		`{"is_error":true,"message":"secret"}`:                `{"is_error":true}`,
		`{"exitCode":"2 secret","isError":"yes"}`:             ``,
		`["secret"]`: ``,
	} {
		if got := string(retainedOmittedPayload([]byte(payload))); got != want {
			t.Errorf("%s: %s", payload, got)
		}
	}
}

func TestPathProofResolvesSymlinksAndFailsClosed(t *testing.T) {
	t.Parallel()
	root, outside := scopeTree(t)
	symlink(t, outside, filepath.Join(root, "escape"))
	symlink(t, filepath.Join(root, ".env.local"), filepath.Join(root, "notes"))
	symlink(t, filepath.Join(root, "missing-target"), filepath.Join(root, "dangling"))
	symlink(t, filepath.Join(root, "sub"), filepath.Join(outside, "into-sub"))
	for name, tc := range map[string]struct {
		target       string
		allowMissing bool
		want         string // empty when the proof must fail
	}{
		"relative":                      {target: "sub/b.go", want: "sub/b.go"},
		"absolute":                      {target: filepath.Join(root, "a.go"), want: "a.go"},
		"outside":                       {target: "../outside/x.go"},
		"symlink out":                   {target: "escape/x.go"},
		"dotdot after symlink":          {target: "escape/../a.go"},
		"dotdot resolves in repo":       {target: filepath.Join(outside, "into-sub") + "/../a.go", want: "a.go"},
		"symlink to a sensitive file":   {target: "notes"},
		"sensitive file":                {target: ".env.local"},
		"missing leaf, write":           {target: "sub/new.go", allowMissing: true, want: "sub/new.go"},
		"missing leaf, read":            {target: "sub/new.go"},
		"missing leaf outside":          {target: "../outside/new.go", allowMissing: true},
		"missing parent":                {target: "nowhere/new.go", allowMissing: true},
		"dangling symlink":              {target: "dangling", allowMissing: true},
		"NUL byte":                      {target: "a.go\x00"},
		"symlinked parent leaving repo": {target: "escape/new.go", allowMissing: true},
	} {
		got, ok := verifyTarget(root, root, tc.target, tc.allowMissing)
		if ok != (tc.want != "") || (ok && got != tc.want) {
			t.Errorf("%s: %q %v", name, got, ok)
		}
	}
	// Each operand carries its own missing-leaf permission.
	if _, ok := verifiedTargets([]ToolTarget{{Path: "new.go", AllowMissing: true}, {Path: "gone.go"}}, root, root); ok {
		t.Error("a missing read operand rode on a creation operand")
	}
	for path, want := range map[string]bool{`C:a.go`: true, `C:`: true, `\a.go`: true, `\\host\share`: true, `C:\a.go`: false, `a\b`: false} {
		if got := ambiguousPath("windows", path); got != want {
			t.Errorf("windows %q ambiguous = %v", path, got)
		}
	}
	if runtime.GOOS == "windows" {
		if _, ok := verifyTarget(root, root, filepath.VolumeName(root)+"a.go", false); ok {
			t.Error("drive-relative path certified")
		}
	}
}

func TestSensitivePaths(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		".env": true, "a/.env.local": true, "/home/u/.ssh": true, "/home/u/.ssh/": true, `C:\Users\u\.aws\config`: true,
		".claude/settings.json": true, "x/.codex": true, ".copilot\\": true, ".gnupg/k": true,
		"deploy/credentials.json": true, "k/server.pem": true, "id_rsa": true, "tls.key": true, "c.p12": true,
		"env.go": false, "a/environment/x": false, "keys.go": false, "ssh/config": false, "docs/aws.md": false, "pem": false,
	} {
		if got := sensitivePath(path); got != want {
			t.Errorf("%q = %v", path, got)
		}
	}
}
