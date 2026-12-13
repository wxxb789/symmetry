import assert from "node:assert/strict";
import { test } from "bun:test";
import { scanBundleSource } from "../lib/csp-bundle.ts";

test("accepts a bundle that only references the precompiled validators", () => {
  assert.deepEqual(scanBundleSource("app.js", "const v=Object.freeze({strictObject:e=>e});function r(e){return v}"), []);
});

test("rejects ajv, new Function and eval", () => {
  assert.deepEqual(scanBundleSource("app.js", "import{a as e}from\"./ajv/dist/2020.js\""), [{ file: "app.js", finding: "ajv" }]);
  assert.deepEqual(scanBundleSource("app.js", "const f=new Function(\"return 1\")"), [{ file: "app.js", finding: "new Function" }]);
  assert.deepEqual(scanBundleSource("app.js", "eval(\"1+1\")"), [{ file: "app.js", finding: "eval" }]);
  assert.deepEqual(scanBundleSource("app.js", "window.eval(\"x\")"), [{ file: "app.js", finding: "eval" }]);
});

test("does not flag a member named eval or an unrelated identifier", () => {
  assert.deepEqual(scanBundleSource("app.js", "obj.evalulate(); obj.retrieval();"), []);
  assert.deepEqual(scanBundleSource("app.js", "const evaluated=true;"), []);
});
