# Gate verdicts use structured producer evidence

**Accepted:** 2026-12-24, owner decision e4947 (Orca item 179), design review D3.

A check reads only exit status and tool-written JSON files. Console text is diagnostic only. No verdict function reads stdout or stderr.

The previous TLC console classifier rejected successful runs when the JVM wrote a harmless `JAVA_TOOL_OPTIONS` banner. Call TLC directly: each check declares its expected exit status, and uses TLC's JSON for stats and traces. Quint test failure controls also require `stage: "testing"` in Quint's `--out` JSON, so a type error cannot satisfy a test-failure control. The [formal gate migration](../goals/archive/0036-structured-formal-gate.md) adopts these interfaces and enforces the boundary with an AST hygiene check.
