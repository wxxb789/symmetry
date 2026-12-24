import assert from "node:assert/strict";
import { test } from "bun:test";
import { mapClockEdgePropertyVerdict, mapClockInitVerdict, mapClockReachVerdict } from "../lib/formal-clock.ts";
import { checkQuintVerifyWrapperStatus, classifyTlcResult, formatTlcDuration, matchesExpectedTlcViolation } from "../lib/formal-tlc.ts";
import type { TlcProcessInput, TlcVerdictKind } from "../lib/formal-tlc.ts";

function frame(code: number, kind: number, body: string): string {
  return `@!@!@STARTMSG ${String(code)}:${String(kind)} @!@!@\n${body}\n@!@!@ENDMSG ${String(code)} @!@!@`;
}

function trace(...values: number[]) {
  const state = values.map((clock, index) => [index + 1, { clock }]);
  const action = state.slice(1).map((next, index) => [state[index], { name: "Step" }, next]);
  return { counterexample: { state, action }, vars: ["clock"] };
}

const completionText = "Model checking completed. No error has been found.";
const complete = frame(2193, 0, completionText);
const statsFrame = frame(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue.");
const depthFrame = frame(2194, 0, "The depth of the complete state graph search is 3.");
const finished = frame(2186, 0, "Finished in 853ms at (2026-12-23)");
const stats = { queue: 0, distinct: 5, initial: 1, generated: 10, diameter: 3, duration: 2, worker: 0 };
const pass = { code: 0, stdout: [complete, statsFrame, depthFrame, finished].join("\n"), stderr: "", statsJson: stats };
const invariant = frame(2110, 1, "Invariant Safety is violated.");
const initInvariant = frame(2107, 1, "Invariant Safety is violated by the initial state:\nclock = 29");
const initProperty = frame(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29");
const actionProperty = frame(2112, 1, "Action property ClockEdgeProperty is violated.");
const temporalProperty = frame(2116, 1, "Temporal property Liveness was violated.\n");
const companion = frame(2121, 1, "The behavior up to this point is:");
const firstState = frame(2217, 4, "1: <Initial predicate>\nclock = 0");
const secondState = frame(2217, 4, "2: <Next>\nclock = 1");
const states = `${firstState}\n${secondState}`;
const safety = { code: 12, stdout: [invariant, companion, states].join("\n"), stderr: "", traceJson: trace(0, 1) };
const runtime = frame(1000, 1, "TLC threw an unexpected exception.");
const syntax = frame(3002, 1, "Parsing failed.");
const queue = (value: string) => frame(2199, 0, `10 states generated, 5 distinct states found, ${value} states left on queue.`);

function probabilityFooter(optimistic: string, actual?: string): string {
  return [completionText,
    "  Estimates of the probability that TLC did not check all reachable states",
    "  because two distinct states had the same fingerprint:",
    `  calculated (optimistic):  val = ${optimistic}`,
    ...(actual === undefined ? [] : [`  based on the actual fingerprints:  val = ${actual}`]),
  ].join("\n");
}

const expectedSafety = { kind: "invariant_violation", name: "Safety", messageCode: 2110 } as const;
const expectedInitProperty = { kind: "property_violation", name: "ClockStartsAtZero", messageCode: 2108 } as const;

test("TLC completion uses the pinned EC 2193 footer and JSON statistics, not console counters", () => {
  for (const [optimistic, actual] of [[".0032", undefined], ["1.6E-11", "2.4E-12"], ["0.0", "0.001"]] as const) {
    const stdout = pass.stdout.replace(complete, frame(2193, 0, probabilityFooter(optimistic, actual))).replaceAll("\n", "\r\n");
    const result = classifyTlcResult({ ...pass, stdout });
    assert.deepEqual([result.kind, result.statesGenerated, result.distinctStates, result.statesLeftOnQueue, result.depth, result.tlcDurationMs],
      ["ok", 10, 5, 0, 3, 2000], optimistic);
  }
  const result = classifyTlcResult({ ...pass, stdout: complete, statsJson: { ...stats, queue: 2 } });
  assert.equal(result.kind, "non_empty_queue");
  assert.equal(result.reason, "tlc_non_empty_queue");
  assert.equal(result.statesLeftOnQueue, 2);
  assert.deepEqual([0, 853, 1250, 3000, 3723000].map(formatTlcDuration), ["0s", "853ms", "1.25s", "3s", "3723s"]);
});

test("only exact framed violations with validated JSON counterexamples can satisfy targeted guards", () => {
  const violation = classifyTlcResult(safety);
  assert.equal(matchesExpectedTlcViolation(violation, expectedSafety), true);
  assert.equal(violation.counterexampleDepth, 2);
  assert.equal(matchesExpectedTlcViolation(violation, { ...expectedSafety, name: "Other" }), false);
  assert.equal(matchesExpectedTlcViolation(violation, { ...expectedSafety, kind: "property_violation" }), false);
  assert.equal(matchesExpectedTlcViolation(violation, { ...expectedSafety, messageCode: 2108 }), false);
  const initial = classifyTlcResult({ ...safety, stdout: initInvariant, traceJson: trace(29) });
  assert.deepEqual([initial.kind, initial.messageCode, initial.violatedInvariant, initial.violatedAtInit, initial.counterexampleDepth],
    ["invariant_violation", 2107, "Safety", true, 1]);
  const property = classifyTlcResult({ ...safety, code: 13, stdout: initProperty, traceJson: trace(29) });
  assert.equal(matchesExpectedTlcViolation(property, expectedInitProperty), true);
  const action = classifyTlcResult({ ...safety, code: 13, stdout: [actionProperty, companion, states].join("\n") });
  assert.deepEqual([action.kind, action.messageCode, action.violatedProperty, action.counterexampleDepth],
    ["property_violation", 2112, "ClockEdgeProperty", 2]);
  const temporal = classifyTlcResult({ ...safety, code: 13, stdout: [temporalProperty,
    frame(2264, 1, "The following behavior constitutes a counter-example:\n"), firstState, frame(2218, 4, "2: Stuttering")].join("\n"), traceJson: trace(0) });
  assert.equal(matchesExpectedTlcViolation(temporal, { kind: "property_violation", name: "Liveness", messageCode: 2116 }), true);
  const deadlock = classifyTlcResult({ ...safety, code: 11, stdout: [frame(2114, 1, "Deadlock reached."), companion, states].join("\n"), statsJson: stats });
  assert.deepEqual([deadlock.kind, deadlock.messageCode, deadlock.counterexampleDepth], ["deadlock", 2114, 2]);
  const quotedOom = classifyTlcResult({ ...safety, stdout: `${invariant}\n${firstState}\n${frame(2217, 4, '2: <Next>\nmsg = "java.lang.OutOfMemoryError"')}` });
  assert.equal(matchesExpectedTlcViolation(quotedOom, expectedSafety), true);
});

test("TLC rejects mixed, unframed, malformed, contradictory, or out-of-order evidence", () => {
  const unparsed = "tlc_output_unparsed", mixed = "mixed_error";
  const cases: [string, TlcProcessInput, TlcVerdictKind][] = [
    ["unframed successful output", { ...pass, stdout: completionText }, unparsed],
    ["missing completion", { ...pass, stdout: frame(2262, 0, "TLC2 Version") }, unparsed],
    ["unframed violation text", { ...safety, stdout: "Invariant Safety is violated." }, unparsed],
    ["stray unframed text after legitimate frames", { ...pass, stdout: `${pass.stdout}\nParsing file other.tla` }, unparsed],
    ["completion with ordinary nonzero exit", { ...pass, code: 12 }, "bad_exit"],
    ["completion with undocumented exit", { ...pass, code: 1 }, "bad_exit"],
    ["completion contradicts JVM OOM exit", { ...pass, code: 3 }, "bad_exit"],
    ["mismatched violation exit", { ...safety, code: 13 }, "bad_exit"],
    ["mixed evaluation error with invariant", { ...safety, stdout: `${safety.stdout}\n${runtime}` }, mixed],
    ["mixed evaluation error precedes exit mismatch", { ...safety, code: 75, stdout: `${safety.stdout}\n${runtime}` }, mixed],
    ["mixed evaluation error with property", { ...safety, code: 13, stdout: `${actionProperty}\n${runtime}` }, mixed],
    ["mixed error on exit 0", { ...pass, stdout: `${pass.stdout}\n${runtime}` }, mixed],
    ["unlisted info cannot hide a later error on exit 0", { ...pass, stdout: [complete, frame(9999, 0, "Unknown"), runtime].join("\n") }, mixed],
    ["unlisted info cannot hide a later mixed violation", { ...safety, stdout: [invariant, frame(9999, 0, "Unknown"), runtime].join("\n") }, mixed],
    ["OOM frame on exit 0", { ...pass, stdout: `${pass.stdout}\n${frame(1001, 1, "OOM")}` }, mixed],
    ["inline framing", { ...pass, stdout: complete.replaceAll("\n", " ") }, unparsed],
    ["quoting completion", { ...pass, stdout: frame(2193, 0, `Quoting: ${completionText}`) }, unparsed],
    ["footer plus OOM diagnostic", { ...pass, stdout: frame(2193, 0, `${probabilityFooter("0.0")}\njava.lang.OutOfMemoryError`) }, unparsed],
    ["fabricated probability line", { ...pass, stdout: frame(2193, 0, probabilityFooter("0.0").replace("calculated", "guessed")) }, unparsed],
    ["completion with duplicate invalid completion and violation", { ...safety, stdout: [complete, frame(2193, 1, "Fake"), invariant].join("\n") }, "bad_exit"],
    ["completion followed by structured OOM on nonzero exit", { ...pass, code: 153, stdout: [complete, frame(1001, 1, "OOM")].join("\n") }, "bad_exit"],
    ["completion with malformed stderr and nonzero exit", { ...pass, code: 12, stderr: "@!@!@STARTMSG 2110:1 @!@!@" }, "bad_exit"],
    ["R8-P2-2: earlier stray ENDMSG cannot hide later completion", { ...safety, stdout: `@!@!@ENDMSG 2185 @!@!@\n${complete}` }, "bad_exit"],
    ["earlier stray ENDMSG forbids a passing verdict", { ...pass, stdout: `@!@!@ENDMSG 2185 @!@!@\n${pass.stdout}` }, unparsed],
    ["ENDMSG mismatch", { ...pass, stdout: complete.replace("ENDMSG 2193", "ENDMSG 2194") }, unparsed],
    ["unterminated stdout cannot be closed on stderr", { ...pass, stdout: "@!@!@STARTMSG 2193:0 @!@!@", stderr: "@!@!@ENDMSG 2193 @!@!@" }, unparsed],
    ["unterminated error after valid completion", { ...pass, stdout: `${pass.stdout}\n@!@!@STARTMSG 1000:1 @!@!@` }, unparsed],
    ["bad MP kind", { ...pass, stdout: `${pass.stdout}\n${frame(1000, 9, "Failure")}` }, unparsed],
    ["malformed STARTMSG", { ...pass, stdout: `${pass.stdout}\n@!@!@STARTMSG 1000:x @!@!@` }, unparsed],
    ["stray marker in payload", { ...pass, stdout: `${pass.stdout}\n${frame(2185, 0, "unexpected @!@!@ marker")}` }, unparsed],
    ["wrong stats MP kind", { ...pass, stdout: pass.stdout.replace(statsFrame, frame(2199, 4, "Not info")) }, unparsed],
    ["unknown info EC", { ...pass, stdout: `${frame(9999, 0, "Unknown")}\n${pass.stdout}` }, unparsed],
    ["ordinary warning with wrong kind", { ...pass, stdout: `${frame(2255, 0, "Not a warning")}\n${pass.stdout}` }, unparsed],
    ["duplicate terminal statistics", { ...pass, stdout: [complete, statsFrame, queue("2"), depthFrame].join("\n") }, unparsed],
    ["duplicate completion", { ...pass, stdout: `${complete}\n${pass.stdout}` }, unparsed],
    ["stat trailer precedes completion", { ...pass, stdout: `${statsFrame}\n${complete}` }, unparsed],
    ["startup frame follows completion", { ...pass, stdout: `${complete}\n${frame(2185, 0, "Starting...")}` }, unparsed],
    ["misordered TLC prelude", { ...pass, stdout: [frame(2189, 0, "Computing initial states..."), frame(2185, 0, "Starting..."), complete].join("\n") }, unparsed],
    ["nested completion", { ...pass, stdout: frame(2185, 0, complete) }, unparsed],
    ["unexpected trace on exit 0", { ...pass, traceJson: trace(0) }, unparsed],
    ["malformed trace artifact on exit 0", { ...pass, traceJson: null }, unparsed],
    ["legacy depth text is not structured diameter", { ...pass, stdout: [complete, statsFrame, frame(2194, 0, "The depth of the complete state graph search is 3.\ntrailing text")].join("\n"), statsJson: { ...stats, diameter: "3" } }, unparsed],
    ["legacy stats payload is not structured counters", { ...pass, stdout: [complete, queue(","), depthFrame].join("\n"), statsJson: { ...stats, queue: "," } }, unparsed],
    ["legacy stats with trailing payload cannot replace structured counters", { ...pass, stdout: [complete, frame(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue.\ntrailing text"), depthFrame].join("\n"), statsJson: undefined }, unparsed],
    ["missing stats JSON despite complete console fields", { ...pass, statsJson: undefined }, unparsed],
    ["missing required structured duration", { ...pass, statsJson: { ...stats, duration: undefined } }, unparsed],
    ["invalid stats count", { ...pass, statsJson: { ...stats, generated: -1 } }, unparsed],
    ["unexpected successful stderr", { ...pass, stderr: "JVM emitted a diagnostic" }, unparsed],
    ["R8-P1-3: cross-stream trace", { ...safety, stdout: invariant, stderr: states }, unparsed],
    ["R8-P1-3: state frames precede primary", { ...safety, stdout: `${states}\n${invariant}` }, unparsed],
    ["companion precedes primary", { ...safety, stdout: `${companion}\n${invariant}\n${states}` }, unparsed],
    ["companion after states", { ...safety, stdout: `${invariant}\n${states}\n${companion}` }, unparsed],
    ["R8-P2-3: framed stderr state string is not JVM OOM", { ...safety, stdout: invariant, stderr: frame(2217, 4, '2: <Next>\nmsg = "unable to create native thread"') }, unparsed],
    ["wrong-kind violation primary", { ...safety, stdout: frame(2110, 2, "Invariant Safety is violated.") }, mixed],
    ["runtime EC with info kind cannot accompany violation", { ...safety, stdout: `${safety.stdout}\n${frame(1000, 0, "TLC threw an unexpected exception.")}` }, mixed],
    ["duplicate invariant violation", { ...safety, stdout: `${safety.stdout}\n${frame(2110, 1, "Invariant Other is violated.")}` }, mixed],
    ["competing initial and action properties", { ...safety, code: 13, stdout: `${initProperty}\n${actionProperty}` }, mixed],
    ["initial violation with behavior companion", { ...safety, stdout: `${initInvariant}\n${companion}`, traceJson: trace(0) }, mixed],
    ["malformed violation symbol", { ...safety, stdout: frame(2110, 1, "Invariant Safety (original) is violated.") }, unparsed],
    ["violation text with undocumented suffix", { ...safety, stdout: frame(2110, 1, "Invariant Safety is violated") }, unparsed],
    ["initial violation missing JSON", { ...safety, stdout: initInvariant, traceJson: undefined }, unparsed],
    ["real-looking console trace without structured data", { ...safety, traceJson: undefined }, unparsed],
    ["forged unframed state", { ...safety, stdout: `${invariant}\nState 9:\nclock = 30` }, unparsed],
    ["forged console state depth without JSON", { ...safety, stdout: `${invariant}\n${frame(2217, 4, "999: garbage")}`, traceJson: undefined }, unparsed],
    ["invalid state tuple shape", { ...safety, traceJson: { ...trace(0), counterexample: { state: [[1, "clock == 29"], [2, "clock => 30"]], action: [] } } }, unparsed],
    ["empty state object", { ...safety, traceJson: { ...trace(0), counterexample: { state: [[1, {}]], action: [] } } }, unparsed],
    ["empty variable list", { ...safety, traceJson: { ...trace(0, 1), vars: [] } }, unparsed],
    ["nonconsecutive levels", { ...safety, traceJson: { ...trace(0, 1), counterexample: { ...trace(0, 1).counterexample, state: [[1, { clock: 0 }], [3, { clock: 1 }]] } } }, unparsed],
    ["one-state behavioral trace", { ...safety, traceJson: trace(0) }, unparsed],
    ["no structured action", { ...safety, traceJson: { ...trace(0, 1), counterexample: { state: [[1, { clock: 0 }], [2, { clock: 1 }]], action: [] } } }, unparsed],
    ["malformed structured action", { ...safety, traceJson: { ...trace(0, 1), counterexample: { state: [[1, { clock: 0 }], [2, { clock: 1 }]], action: [true] } } }, unparsed],
    ["deadlock missing stats", { ...safety, code: 11, stdout: frame(2114, 1, "Deadlock reached.") }, unparsed],
    ["deadlock missing trace", { ...safety, code: 11, stdout: frame(2114, 1, "Deadlock reached."), statsJson: stats, traceJson: undefined }, unparsed],
  ];
  for (const kind of [0, 2, 3, 4]) {
    cases.push([`R8-P1-2: wrong MP companion kind ${String(kind)}`,
      { ...safety, stdout: [invariant, frame(2121, kind, "The behavior up to this point is:"), states].join("\n") }, mixed]);
  }
  for (const value of ["0x0", "-0", "", "Infinity", "2", "1e-11", "1.2E-12 trailing text"]) {
    cases.push([`invalid probability ${value}`, { ...pass, stdout: frame(2193, 0, probabilityFooter(value)) }, unparsed]);
  }
  for (const [name, input, expected] of cases) {
    const verdict = classifyTlcResult(input);
    assert.equal(verdict.kind, expected, `${name}: ${verdict.detail}`);
    assert.equal(verdict.counterexampleDepth, 0, name);
    assert.equal(matchesExpectedTlcViolation(verdict, expectedSafety), false, name);
    assert.equal(matchesExpectedTlcViolation(verdict, expectedInitProperty), false, name);
  }
});

test("TLC negative exits use the documented codes and exact typed error frames", () => {
  const divZero = frame(2179, 0, "The second argument of \\div is 0.");
  const invariantEvaluation = frame(2111, 1, `Evaluating invariant DivZ failed.\n${divZero}`);
  const actionEvaluation = frame(2113, 1, `Evaluating action property ClockEdgeProperty failed.\n${divZero}`);
  const evalTrace = [companion, states, statsFrame, depthFrame, finished];
  for (const [code, stdout, stderr, kind, messageCode, timedOut] of [
    [null, "", "Killed", "timeout", null, true],
    [3, "", "Terminating due to java.lang.OutOfMemoryError: Java heap space", "oom", null],
    [3, "", "Native memory allocation (mmap) failed to map 100 bytes", "oom", null],
    [3, "", "Native memory allocation (malloc) failed to allocate 100 bytes", "oom", null],
    [255, frame(1001, 1, "OOM"), "", "oom", 1001],
    [255, frame(1002, 1, "Init OOM"), "", "oom", 1002],
    [255, frame(1003, 1, "Liveness OOM"), "", "oom", 1003],
    [255, frame(1001, 0, "Fake OOM"), "", "tlc_output_unparsed", 1001],
    [255, frame(2185, 0, frame(1001, 1, "Nested OOM")), "", "tlc_output_unparsed", 1001],
    [255, [finished, frame(1001, 1, "Late OOM")].join("\n"), "", "tlc_output_unparsed", 1001],
    [150, syntax, "", "syntax_error", 3002],
    [151, frame(5002, 1, "CFG parse error"), "", "syntax_error", 5002],
    [151, frame(2229, 1, "Configuration error."), "", "syntax_error", 2229],
    [75, runtime, "", "runtime_error", 1000],
    [152, "", "", "runtime_error", null],
    [255, frame(2179, 1, "Division by zero"), "", "runtime_error", 2179],
    [76, [invariantEvaluation, ...evalTrace].join("\n"), "", "runtime_error", 2111],
    [77, [actionEvaluation, ...evalTrace].join("\n"), "", "runtime_error", 2113],
    [13, [actionEvaluation.replace("2179:0", "2179:1"), ...evalTrace].join("\n"), "", "runtime_error", 2113],
    [76, [invariantEvaluation, states, companion].join("\n"), "", "tlc_output_unparsed", 2111],
    [76, [frame(2185, 0, divZero), invariantEvaluation, ...evalTrace].join("\n"), "", "tlc_output_unparsed", 2179],
    [75, [runtime, ...evalTrace].join("\n"), "", "tlc_output_unparsed", 2121],
    [9, frame(2262, 0, "Version"), "", "unknown_exit", null],
    [10, "", "", "unknown_exit", null],
    [14, "", "", "unknown_exit", null],
    [127, "", "", "unknown_exit", null],
    [255, "", "java.lang.OutOfMemoryError", "tlc_output_unparsed", null],
  ] as const) {
    const verdict = classifyTlcResult({ code, stdout, stderr, ...(timedOut === undefined ? {} : { timedOut }) });
    assert.deepEqual([verdict.kind, verdict.messageCode], [kind, messageCode], verdict.detail);
    assert.equal(verdict.reason, kind === "tlc_output_unparsed" ? kind : `tlc_${kind}`);
  }
});

test("Quint wrapper pass requires verifying JSON and exit zero, not silent stderr", () => {
  const result = { code: 0, stdout: "[ok] No violation found (1565ms).", stderr: "" };
  const evidence = { stage: "verifying", status: "ok", errors: [], invariants: ["Safety"] };
  assert.equal(checkQuintVerifyWrapperStatus({ ...result, stdout: "" }, evidence).ok, true);
  assert.equal(checkQuintVerifyWrapperStatus({ ...result, stderr: 'ERROR: The process "40944" not found.\r\n' }, evidence).ok, true);
  for (const invalid of [undefined, null, { ...evidence, stage: "compiling" }, { ...evidence, status: "violation" },
    { ...evidence, errors: [{ message: "Failure" }] }, { ...evidence, invariants: "Safety" }]) {
    assert.equal(checkQuintVerifyWrapperStatus(result, invalid).reason, "quint_verify_failed");
  }
  for (const code of [1, 3, 75]) assert.equal(checkQuintVerifyWrapperStatus({ ...result, code }, evidence).reason, "quint_verify_failed");
  assert.equal(checkQuintVerifyWrapperStatus({ ...result, timedOut: true }, evidence).reason, "quint_verify_timeout");
});

test("clock schedule guards isolate ClockStartsAtZero from reachability and edge proofs", () => {
  const spec = "spec.qnt";
  const clean = classifyTlcResult(pass);
  const initFail = classifyTlcResult({ ...safety, code: 13, stdout: initProperty, traceJson: trace(29) });
  assert.equal(mapClockInitVerdict(initFail, spec).reason, "clock_init_nonzero");
  const wrongEcInit = classifyTlcResult({ ...safety, code: 13, stdout: actionProperty.replace("ClockEdgeProperty", "ClockStartsAtZero") });
  assert.equal(mapClockInitVerdict(wrongEcInit, spec).reason, "property_violation");
  assert.equal(mapClockInitVerdict(clean, spec).ok, true);
  const reach = { ...safety, stdout: invariant.replace("Safety", "ClockScheduleNotReached") };
  assert.equal(mapClockReachVerdict(classifyTlcResult({ ...reach, traceJson: trace(0, 10, 30) }), spec, [10, 30]).ok, true);
  assert.equal(mapClockReachVerdict(classifyTlcResult({ ...reach, traceJson: trace(0, 30) }), spec, [10, 30]).reason, "clock_schedule_mismatch");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ ...reach, stdout: initInvariant.replace("Safety", "ClockScheduleNotReached"), traceJson: trace(30) }), spec, [10, 30]).reason, "clock_schedule_mismatch");
  assert.equal(mapClockReachVerdict(clean, spec, [10, 30]).reason, "clock_schedule_mismatch");
  const edge = classifyTlcResult({ ...safety, code: 13, stdout: actionProperty });
  assert.equal(mapClockEdgePropertyVerdict(edge, spec).reason, "clock_schedule_mismatch");
  const mixed = classifyTlcResult({ ...safety, code: 13, stdout: `${actionProperty}\n${runtime}` });
  assert.equal(mapClockEdgePropertyVerdict(mixed, spec).reason, "tlc_mixed_error");
});
