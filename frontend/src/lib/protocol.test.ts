import { describe, expect, it } from "vitest";
import { PROTOCOL_VERSION, PROTOCOL_VERSION_HEADER, harnessLabel, retryDisposition } from "./protocol.ts";

describe("protocol contract surface", () => {
  it("pins the compiled protocol version and its header", () => {
    expect(PROTOCOL_VERSION).toMatch(/^2[.]\d+([.]\d+)*$/);
    expect(PROTOCOL_VERSION_HEADER).toBe("X-Symmetry-Protocol-Version");
  });

  it("labels every contract HarnessKind", () => {
    expect(harnessLabel("claude_code")).toBe("Claude Code");
    expect(harnessLabel("copilot")).toBe("Copilot");
    expect(harnessLabel("antigravity")).toBe("Antigravity");
    expect(harnessLabel(null)).toBe("Agent");
    expect(harnessLabel("legacy_kind")).toBe("legacy_kind");
  });

  it("reads the server-owned retry disposition and refuses unknown codes", () => {
    expect(retryDisposition({ error: "head_advanced" })).toBe("after_refresh");
    expect(retryDisposition({ error: "incarnation_overflow" })).toBe("reconcile");
    expect(retryDisposition({ error: "search_timeout" })).toBe("backoff");
    expect(retryDisposition({ error: "forbidden" })).toBe("never");
    expect(retryDisposition({ error: "not_in_the_catalog" })).toBeNull();
    expect(retryDisposition({ detail: "no code" })).toBeNull();
    expect(retryDisposition("head_advanced")).toBeNull();
    expect(retryDisposition(null)).toBeNull();
  });
});
