package collector

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
)

const OmittedAdHocScope = "[OMITTED:UNVERIFIED_AD_HOC_TOOL_SCOPE]"

var opaqueShellTools = map[string]struct{}{
	"bash": {}, "sh": {}, "pwsh": {}, "powershell": {}, "cmd": {}, "exec": {},
	"shell": {}, "zsh": {},
}

// IsOpaqueTool reports whether a tool body cannot be statically scoped to the
// bound worktree: shell commands and external MCP calls.
func IsOpaqueTool(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if _, ok := opaqueShellTools[n]; ok {
		return true
	}
	return strings.HasPrefix(n, "mcp__") || strings.HasPrefix(n, "mcp_") ||
		strings.HasPrefix(n, "mcp.") || strings.HasPrefix(n, "mcp:")
}

func sensitivePath(path string) bool {
	lower := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	base := lower
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		base = lower[idx+1:]
	}
	if strings.HasPrefix(base, ".env") || strings.Contains(base, "credentials") {
		return true
	}
	if strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, "_rsa") {
		return true
	}
	for _, segment := range []string{"/.ssh/", "/.aws/", "/.claude/", "/.codex/"} {
		if strings.Contains(lower, segment) || strings.HasPrefix(lower, strings.TrimPrefix(segment, "/")) {
			return true
		}
	}
	return false
}

func containedPath(root, cwd, target string) bool {
	if root == "" || target == "" {
		return false
	}
	target = filepath.FromSlash(target)
	path := target
	if isRelativePath(path) {
		if cwd == "" {
			return false
		}
		path = filepath.Join(cwd, path)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	pathAbs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(pathAbs); err == nil {
		pathAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolved
	}
	if runtime.GOOS == "windows" {
		rootAbs = strings.ToLower(rootAbs)
		pathAbs = strings.ToLower(pathAbs)
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func verifiedTargets(targets []string, ref SourceRef) ([]string, bool) {
	verified := make([]string, 0, len(targets))
	allInside := true
	for _, raw := range targets {
		target := normalizeToolPath(raw)
		if target == "" {
			continue
		}
		if sensitivePath(target) || !containedPath(ref.WorktreeToplevel, ref.CWD, target) {
			allInside = false
			continue
		}
		verified = append(verified, raw)
	}
	return NormalizeFilesTouched(verified), allInside
}

// adHocScopeDecision reports whether a tool result body must be replaced by
// OmittedAdHocScope and which touched paths survive verification.
func adHocScopeDecision(ref SourceRef, draft TurnDraft) (bool, []string) {
	if ref.Origin != OriginLocalAdhoc {
		return false, NormalizeFilesTouched(draft.FilesTouched)
	}
	targets := draft.ToolTargets
	if len(targets) == 0 {
		targets = draft.FilesTouched
	}
	files, allInside := verifiedTargets(targets, ref)
	if draft.Role != RoleToolResult {
		return false, files
	}
	if ref.WorktreeToplevel == "" || !allInside || IsOpaqueTool(draft.ToolName) || draft.ToolName == "" {
		return true, files
	}
	return false, files
}

// retainedOmittedPayload keeps only non-body scalars when a body is omitted.
func retainedOmittedPayload(payload json.RawMessage, scrubber Scrubber) json.RawMessage {
	if len(payload) == 0 {
		return nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(payload, &object) != nil {
		return nil
	}
	out := make(map[string]json.RawMessage)
	for _, key := range []string{"exit_code", "exitCode"} {
		if raw, ok := object[key]; ok && isJSONNumber(raw) {
			out[key] = raw
		}
	}
	for _, key := range []string{"is_error", "isError"} {
		if raw, ok := object[key]; ok && (string(raw) == "true" || string(raw) == "false") {
			out[key] = raw
		}
	}
	if raw, ok := object["status"]; ok {
		var status string
		if json.Unmarshal(raw, &status) == nil {
			status = scrubber.ScrubText(status)
			if encoded, err := json.Marshal(status); err == nil {
				out["status"] = encoded
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return encoded
}

func isJSONNumber(raw json.RawMessage) bool {
	first := strings.TrimSpace(string(raw))
	if first == "" {
		return false
	}
	c := first[0]
	return c == '-' || (c >= '0' && c <= '9')
}
