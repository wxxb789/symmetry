import assert from "node:assert/strict";
import { test } from "bun:test";
import { scanBundleSource } from "../lib/csp-bundle.ts";
import { assertCspPinsFrontend, assertServedCspHashes, cspDirective, inlineScriptHashes } from "../lib/csp.ts";

test("a built bundle that generates code at runtime is rejected", () => {
  const cases: Array<[string, string[]]> = [
    ['import Ajv from "ajv";', ["ajv"]],
    ["const f = new  Function ('return 1')", ["new Function"]],
    ["eval(x)", ["eval"]],
    ["window.eval (x)", ["eval"]],
    ["retrieval(x); medieval(y); $eval(z); new FunctionRegistry(); const navajvo = 1;", []],
  ];
  for (const [source, findings] of cases) {
    assert.deepEqual(scanBundleSource("app.js", source).map((entry) => entry.finding), findings, source);
  }
});

const boot = "<script>boot()</script>";
const html = `<head>${boot}<script type="module" src="/main.ts"></script></head>`;
const [hash = ""] = inlineScriptHashes(html);
const csp = (sources: string): string => `default-src 'self'; script-src ${sources}; style-src 'self'`;

test("script-src pins exactly the one inline theme-boot script", () => {
  assert.doesNotThrow(() => assertCspPinsFrontend(html, csp(`'self' '${hash}'`)));
  const cases: Array<[string, string, string, RegExp]> = [
    ["missing hash", html, csp("'self'"), /must pin/],
    ["stale hash", html, csp(`'${hash}' 'sha256-AAAA'`), /stale inline script hash sha256-AAAA/],
    ["unsafe-inline", html, csp(`'${hash}' 'unsafe-inline'`), /unsafe-inline/],
    ["unsafe-eval", html, csp(`'${hash}' 'unsafe-eval'`), /unsafe-eval/],
    ["no script-src", html, "default-src 'self'", /no script-src/],
    ["second inline script", `${html}<script>more()</script>`, csp(`'${hash}'`), /exactly one inline/],
  ];
  for (const [label, page, policy, problem] of cases) assert.throws(() => assertCspPinsFrontend(page, policy), problem, label);
});

test("a served policy carries exactly the expected hashes", () => {
  assert.doesNotThrow(() => assertServedCspHashes(csp(`'self' '${hash}'`), [hash]));
  for (const served of ["'self'", `'${hash}' 'sha256-AAAA'`]) {
    assert.throws(() => assertServedCspHashes(csp(served), [hash]), /hashes are/);
  }
  assert.throws(() => assertServedCspHashes("default-src 'self'", [hash]), /no script-src/);
});

test("a directive is matched by its exact name", () => {
  const policy = "script-src-elem 'none'; Script-Src 'self' ; x-script-src *";
  assert.equal(cspDirective(policy, "script-src"), "'self'");
  assert.equal(cspDirective("script-src-elem 'none'", "script-src"), null);
});
