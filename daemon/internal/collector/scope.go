package collector

import (
	"encoding/json"
	"strings"
)

const OmittedAdHocScope = "[OMITTED:UNVERIFIED_AD_HOC_TOOL_SCOPE]"

// ToolClass is the provider's native semantics for a tool invocation. Ad-hoc
// scope decisions use this classification rather than a name denylist, so a
// provider-specific shell or MCP spelling cannot slip through as a file tool.
type ToolClass string

const (
	ToolClassFile  ToolClass = "file"
	ToolClassShell ToolClass = "shell"
	ToolClassMCP   ToolClass = "mcp"
	ToolClassOther ToolClass = "other"
)

// Structured reports whether the class names a bounded file operation whose
// targets can be statically certified.
func (c ToolClass) Structured() bool { return c == ToolClassFile }

func sensitivePath(path string) bool {
	lower := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	for _, part := range strings.Split(lower, "/") {
		if part == "" || part == "." {
			continue
		}
		switch part {
		case ".ssh", ".aws", ".claude", ".codex", ".copilot", ".gnupg":
			return true
		}
		if strings.HasPrefix(part, ".env") || strings.Contains(part, "credentials") {
			return true
		}
		if strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, "_rsa") ||
			strings.HasSuffix(part, ".key") || strings.HasSuffix(part, ".p12") {
			return true
		}
	}
	return false
}

// verifiedTargets certifies every recorded target. ok is true only when at
// least one target exists and every one of them resolves inside the bound
// worktree with a non-sensitive resolved name. Verified paths are returned
// repo-relative, never as the caller's spelling. Missing-leaf certification is
// strictly per-operand via target.AllowMissing.
func verifiedTargets(targets []ToolTarget, root, cwd string) ([]string, bool) {
	if root == "" || len(targets) == 0 {
		return nil, false
	}
	verified := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if strings.TrimSpace(target.Path) == "" {
			return nil, false
		}
		rel, ok := verifyTarget(root, cwd, target.Path, target.AllowMissing)
		if !ok {
			return nil, false
		}
		if _, duplicate := seen[rel]; duplicate {
			continue
		}
		seen[rel] = struct{}{}
		verified = append(verified, rel)
	}
	if len(verified) == 0 {
		return nil, false
	}
	return NormalizeFilesTouched(verified), true
}

// adHocScopeDecision decides whether a draft body may be uploaded for an
// ad-hoc local session. It returns the verified file metadata and whether the
// body must be replaced by the omission marker.
func adHocScopeDecision(ref SourceRef, draft TurnDraft) (bool, []string) {
	if ref.Binding.Origin != OriginLocalAdhoc {
		return false, NormalizeFilesTouched(draft.FilesTouched)
	}
	if draft.TargetOverflow {
		if draft.Role == RoleToolResult {
			return true, nil
		}
		return false, nil
	}
	targets := draft.ToolTargets
	if len(targets) == 0 && len(draft.FilesTouched) > 0 {
		targets = make([]ToolTarget, len(draft.FilesTouched))
		for i, p := range draft.FilesTouched {
			targets[i] = ToolTarget{Path: p}
		}
	}
	files, allInside := verifiedTargets(targets, ref.WorktreeToplevel, ref.CWD)
	if draft.Role != RoleToolResult {
		return false, files
	}
	if !draft.ToolClass.Structured() || draft.ToolName == "" || !allInside {
		return true, files
	}
	return false, files
}

// retainedOmittedPayload keeps only bounded, typed omission metadata for an
// omitted body. Free-form status text carries no scope proof and is dropped.
func retainedOmittedPayload(payload json.RawMessage) json.RawMessage {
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
