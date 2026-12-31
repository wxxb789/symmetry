import assert from "node:assert/strict";
import { test } from "bun:test";
import { executeChecks, renderHuman, verdict } from "../lib/report.ts";
import type { Check, CheckRecord, Status } from "../lib/types.ts";
import { fakeContext } from "./support.ts";

const record = (id: string, status: Status, ms = 0): CheckRecord => ({ id, title: id, status, detail: "", ms });
const check = (id: string, run: Check["run"], optional?: Check["optional"]): Check => ({
  id,
  title: id,
  group: "g",
  run,
  ...(optional === undefined ? {} : { optional }),
});

test("a required check that does not pass fails the gate; an optional one only makes it partial", () => {
  for (const status of ["SKIP", "BOUNDARY"] as const) {
    const required = verdict([record("ok", "PASS"), record("x", status)]);
    assert.equal(required.ok, false, status);
    assert.equal(required.results[1]?.status, "FAIL", status);
    assert.match(required.results[1]?.detail ?? "", new RegExp(`required check reported ${status}`));

    const optional = verdict([record("ok", "PASS"), record("x", status)], ["ok"]);
    assert.equal(optional.ok, true, status);
    assert.match(renderHuman(optional), /^GATE: PASS \(partial: x\)$/m);
  }
  assert.equal(verdict([record("ok", "PASS"), record("x", "FAIL")], ["ok"]).ok, false);
});

test("a gate that executed nothing fails", () => {
  for (const results of [[], [record("a", "SKIP"), record("b", "BOUNDARY")]]) {
    const outcome = verdict(results, []);
    assert.equal(outcome.ok, false);
    const report = renderHuman(outcome);
    assert.match(report, /^no checks executed$/m);
    assert.match(report, /^GATE: FAIL$/m);
  }
});

test("a check that throws, rejects or returns no recognised status fails closed", async () => {
  const cases: Array<[Check["run"], Status, RegExp]> = [
    [() => { throw new Error("sync boom"); }, "FAIL", /^sync boom\b/],
    [async () => { throw new Error("async boom"); }, "FAIL", /^async boom\b/],
    [() => undefined as never, "FAIL", /^check returned an invalid result\b/],
    [() => ({ status: "OK" }) as never, "FAIL", /^check returned an invalid result\b/],
    [() => ({ detail: "no status" }) as never, "FAIL", /^check returned an invalid result\b/],
    [() => "PASS" as never, "PASS", /^$/],
  ];
  const outcome = await executeChecks(cases.map(([run], index) => check(`c${String(index)}`, run)), fakeContext());
  cases.forEach(([, status, detail], index) => {
    assert.equal(outcome.results[index]?.status, status, String(index));
    assert.match(outcome.results[index]?.detail ?? "", detail, String(index));
  });
});

test("human output lists timings slowest first", () => {
  const report = renderHuman(verdict([record("quick", "PASS", 10), record("slow", "PASS", 9000), record("mid", "PASS", 500)]));
  const timings = report.slice(report.indexOf("Timing (slowest first):"));
  assert.deepEqual(timings.match(/quick|slow(?!est)|mid/g), ["slow", "mid", "quick"]);
});
