import assert from "node:assert/strict";
import { test } from "bun:test";
import eolChecks, { findEolViolations } from "../checks/eol.ts";
import { executeChecks } from "../lib/report.ts";
import { fakeContext, processResult } from "./support.ts";

const line = (index: string, file: string): string => `${index}    w/lf    attr/                 \t${file}`;

test("only LF, binary and line-ending-free index entries pass", () => {
  const output = [line("i/lf", "a"), line("i/-text", "b.png"), line("i/none", ".gitkeep"), line("i/crlf", "c d"), line("i/mixed", "e"), "no tab", ""].join("\n");
  assert.deepEqual(findEolViolations(output), {
    violations: [{ file: "c d", marker: "i/crlf" }, { file: "e", marker: "i/mixed" }],
    malformed: ["no tab"],
  });
});

test("the eol check passes on clean entries and fails on violations, garbage or an empty listing", async () => {
  const cases: Array<[string, "PASS" | "FAIL", RegExp]> = [
    [line("i/lf", "a"), "PASS", /1 tracked paths/],
    [line("i/crlf", "bad.ts"), "FAIL", /bad\.ts \(i\/crlf\)/],
    ["garbage", "FAIL", /unparsable/],
    ["", "FAIL", /0 tracked files/],
  ];
  for (const [stdout, status, detail] of cases) {
    const context = fakeContext(async () => processResult({ stdout }));
    const { results } = await executeChecks(eolChecks, context);
    assert.equal(results[0]?.status, status, stdout);
    assert.match(results[0]?.detail ?? "", detail);
  }
});
