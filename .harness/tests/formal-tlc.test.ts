import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
  EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
  EC_TLC_PROPERTY_VIOLATED_INITIAL,
  EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
  checkQuintVerifyWrapperStatus,
  classifyTlcResult,
  formatTlcDuration,
  matchesExpectedTlcViolation,
  parseTlcDurationMs,
  parseTlcToolStream,
} from "../lib/formal-tlc.ts";
import type { TlcProcessInput, TlcVerdictKind } from "../lib/formal-tlc.ts";
import { mapClockEdgePropertyVerdict, mapClockInitVerdict, mapClockReachVerdict } from "../lib/formal-clock.ts";

function toolMsg(code: number, kind: number, body: string): string {
  return `@!@!@STARTMSG ${String(code)}:${String(kind)} @!@!@\n${body}\n@!@!@ENDMSG ${String(code)} @!@!@`;
}

test("TLC duration parsing handles milliseconds, seconds, minutes, and hours", () => {
  assert.equal(parseTlcDurationMs("Finished in 853ms at (2026-12-23)"), 853);
  assert.equal(formatTlcDuration(853), "853ms");
  assert.equal(formatTlcDuration(0), "0s");
  assert.equal(formatTlcDuration(3000), "3s");
  assert.equal(formatTlcDuration(1250), "1.25s");
  assert.equal(parseTlcDurationMs("Finished in 3s at (2026-12-19)"), 3000);
  assert.equal(parseTlcDurationMs("Finished in 01min 12s at (2026-12-19)"), 72000);
  assert.equal(parseTlcDurationMs("Finished in 1h 02min 03s at (2026-12-19)"), 3723000);
  assert.equal(parseTlcDurationMs("no duration here"), 0);
});

test("classifyTlcResult table-driven matrix enforces fail-closed -tool verdict classification", () => {
  const okFrames = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
    toolMsg(2186, 0, "Finished in 853ms at (2026-12-23)"),
  ].join("\n");

  const matrix: Array<{
    name: string;
    input: TlcProcessInput;
    expectedKind: TlcVerdictKind;
    expectedReason: string;
    expectedInvariant?: string;
    expectedProperty?: string;
    expectedDurationMs?: number;
  }> = [
    {
      name: "clean completion with empty queue and sub-second duration",
      input: { code: 0, stdout: okFrames, stderr: "" },
      expectedKind: "ok",
      expectedReason: "",
      expectedDurationMs: 853,
    },
    {
      name: "clean completion with pinned TLC2 optimistic + actual fingerprint probability footer",
      input: {
        code: 0,
        stdout: [
          toolMsg(
            2193,
            0,
            [
              "Model checking completed. No error has been found.",
              "  Estimates of the probability that TLC did not check all reachable states",
              "  because two distinct states had the same fingerprint:",
              "  calculated (optimistic):  val = 1.6E-11",
              "  based on the actual fingerprints:  val = 2.4E-12",
            ].join("\n"),
          ),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
          toolMsg(2186, 0, "Finished in 853ms at (2026-12-23)"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "ok",
      expectedReason: "",
      expectedDurationMs: 853,
    },
    {
      name: "unframed output with exit 0 fails closed as unparsed",
      input: {
        code: 0,
        stdout:
          "Model checking completed. No error has been found.\n10 states generated, 5 distinct states found, 0 states left on queue.\nThe depth of the complete state graph search is 3.",
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "framed exit 0 missing completion proof fails closed as unparsed",
      input: { code: 0, stdout: toolMsg(2262, 0, "TLC2 Version 2026"), stderr: "" },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "unframed violation text with exit 12 fails closed as unparsed",
      input: { code: 12, stdout: "Invariant Safety is violated.", stderr: "" },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "success message with bad exit code fails closed as bad_exit",
      input: { code: 1, stdout: okFrames, stderr: "" },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "non-empty state queue with exit 0 fails closed as non_empty_queue",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 2 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "non_empty_queue",
      expectedReason: "tlc_non_empty_queue",
    },
    {
      name: "invariant violation mixed with EC 1000 error frame (exit 12) fails closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "invariant violation mixed with EC 1000 error frame (exit 75) fails closed as mixed_error",
      input: {
        code: 75,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "property violation mixed with EC 1000 error frame fails closed as mixed_error",
      input: {
        code: 13,
        stdout: [
          toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
          toolMsg(1000, 1, "TLC threw an unexpected exception."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "exit 0 paired with error frame fails closed as mixed_error",
      input: {
        code: 0,
        stdout: `${okFrames}\n${toolMsg(1000, 1, "TLC threw an unexpected exception.")}`,
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "violation frame with mismatched exit code fails closed as bad_exit",
      input: {
        code: 13,
        stdout: toolMsg(2110, 1, "Invariant Safety is violated."),
        stderr: "",
      },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "timeout fails closed as timeout",
      input: { code: null, stdout: okFrames, stderr: "timed out", timedOut: true },
      expectedKind: "timeout",
      expectedReason: "tlc_timeout",
    },
    {
      name: "clean deadlock (exit 11 + EC 2114)",
      input: {
        code: 11,
        stdout: `${toolMsg(2114, 1, "Deadlock reached.")}\n${toolMsg(2121, 1, "The behavior up to this point is:")}`,
        stderr: "",
      },
      expectedKind: "deadlock",
      expectedReason: "deadlock",
    },
    {
      name: "JVM OutOfMemoryError fails closed as oom",
      input: { code: 1, stdout: "", stderr: "java.lang.OutOfMemoryError: Java heap space" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1001 OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1001, 1, "TLC ran out of memory."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1002 init OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1002, 1, "Too many initial states."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "TLC EC 1003 liveness OOM fails closed as oom",
      input: { code: 153, stdout: toolMsg(1003, 1, "Liveness out of memory."), stderr: "" },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "SANY syntax error (exit 150 + EC 3002) fails closed as syntax_error",
      input: { code: 150, stdout: toolMsg(3002, 1, "Parsing or semantic analysis failed."), stderr: "" },
      expectedKind: "syntax_error",
      expectedReason: "tlc_syntax_error",
    },
    {
      name: "CFG parse error (exit 151 + EC 5002) fails closed as syntax_error",
      input: { code: 151, stdout: toolMsg(5002, 1, "Config syntax error."), stderr: "" },
      expectedKind: "syntax_error",
      expectedReason: "tlc_syntax_error",
    },
    {
      name: "runtime eval error (exit 75 + EC 1000) fails closed as runtime_error",
      input: { code: 75, stdout: toolMsg(1000, 1, "TLC threw an unexpected exception."), stderr: "" },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "runtime division error (exit 255 + EC 2179) fails closed as runtime_error",
      input: { code: 255, stdout: toolMsg(2179, 1, "The second argument of \\div is 0."), stderr: "" },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "real nested TLC frames (EC 2179 inside EC 2111, exit 76) classify as runtime_error",
      input: {
        code: 76,
        stdout: [
          "@!@!@STARTMSG 2111:1 @!@!@",
          "Evaluating invariant Safety failed.",
          "@!@!@STARTMSG 2179:1 @!@!@",
          "The second argument of \\div is 0.",
          "@!@!@ENDMSG 2179 @!@!@",
          "@!@!@ENDMSG 2111 @!@!@",
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "inline STARTMSG/ENDMSG without standalone line boundaries fails closed as unparsed",
      input: {
        code: 0,
        stdout:
          "@!@!@STARTMSG 2193:0 @!@!@ Model checking completed. No error has been found. @!@!@ENDMSG 2193 @!@!@",
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2193 merely quoting completion sentence fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "NOTE: Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "stdout unterminated frame closed by stderr ENDMSG fails closed as unparsed",
      input: {
        code: 0,
        stdout: `@!@!@STARTMSG 2193:0 @!@!@\nModel checking completed. No error has been found.\n${toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue.")}\n${toolMsg(2194, 0, "The depth of the complete state graph search is 3.")}`,
        stderr: "@!@!@ENDMSG 2193 @!@!@",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2194 depth frame with trailing unparsed text fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3.\nextra garbage"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2193 containing JVM OOM diagnostic after probability footer fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(
            2193,
            0,
            "Model checking completed. No error has been found.\nEstimates of the probability that TLC did not check all reachable states\njava.lang.OutOfMemoryError: Java heap space",
          ),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2193 success plus invalid duplicate EC 2193 paired with EC 2110 fails closed as bad_exit",
      input: {
        code: 12,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2193, 0, "corrupted duplicate"),
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "EC 2193 completion followed by EC 1001 OOM with non-zero exit fails closed as bad_exit",
      input: {
        code: 255,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(1001, 1, "TLC ran out of memory."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "EC 2193 completion on stdout with malformed stderr frame and non-zero exit fails closed as bad_exit",
      input: {
        code: 12,
        stdout: toolMsg(2193, 0, "Model checking completed. No error has been found."),
        stderr: "@!@!@STARTMSG 1000:1 @!@!@\nunterminated stderr frame",
      },
      expectedKind: "bad_exit",
      expectedReason: "tlc_bad_exit",
    },
    {
      name: "EC 2193 with fabricated probability footer fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(
            2193,
            0,
            "Model checking completed. No error has been found.\n  Estimates of the probability that TLC did not check all reachable states\n  because two distinct states had the same fingerprint:\n  observed: not a probability",
          ),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2199 stats frame with non-zero MP kind (4) fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 4, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2110 paired with TLCBUG companion frame EC 2121:2 fails closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2121, 2, "TLC internal bug on companion code"),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
          toolMsg(2217, 4, "2: <q_step>\nx = 2"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "primary EC 2110 with MP kind=2 (TLCBUG) fails closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 2, "Invariant Safety is violated."),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "EC 2110 mixed with EC 1000 emitted with MP kind=0 fails closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(1000, 0, "TLC threw an unexpected exception."),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "unknown exit code with framed non-error output fails closed as unknown_exit",
      input: { code: 42, stdout: toolMsg(2185, 0, "Starting..."), stderr: "" },
      expectedKind: "unknown_exit",
      expectedReason: "tlc_unknown_exit",
    },
    {
      name: "unknown exit code with empty output fails closed as unknown_exit",
      input: { code: 137, stdout: "", stderr: "" },
      expectedKind: "unknown_exit",
      expectedReason: "tlc_unknown_exit",
    },
    {
      name: "clean invariant violation (exit 12 + EC 2110)",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2121, 1, "The behavior up to this point is:"),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
          toolMsg(2217, 4, "2: <q_step>\nx = 2"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "invariant_violation",
      expectedReason: "invariant_violation",
      expectedInvariant: "Safety",
    },
    {
      name: "clean initial property violation (exit 13 + EC 2108)",
      input: {
        code: 13,
        stdout: toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "ClockStartsAtZero",
    },
    {
      name: "clean action property violation (exit 13 + EC 2112)",
      input: {
        code: 13,
        stdout: [
          toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."),
          toolMsg(2121, 1, "The behavior up to this point is:"),
          toolMsg(2217, 4, "1: <Initial predicate>\nclock = 0"),
          toolMsg(2217, 4, "2: <q_step>\nclock = 29"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "ClockEdgeProperty",
    },
    {
      name: "clean temporal property violation with EC 2264 companion (exit 13 + EC 2116)",
      input: {
        code: 13,
        stdout: [
          toolMsg(2116, 1, "Temporal property Liveness was violated."),
          toolMsg(2264, 1, "Counterexample trace follows:"),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "property_violation",
      expectedReason: "property_violation",
      expectedProperty: "Liveness",
    },
    {
      name: "action property evaluation failure (exit 13 + EC 2113) fails closed as runtime_error",
      input: {
        code: 13,
        stdout: toolMsg(2113, 1, "Evaluating action property ClockEdgeProperty failed."),
        stderr: "",
      },
      expectedKind: "runtime_error",
      expectedReason: "tlc_runtime_error",
    },
    {
      name: "unterminated STARTMSG error appended after valid ok frames fails closed as unparsed",
      input: {
        code: 0,
        stdout: `${okFrames}\n@!@!@STARTMSG 1000:1 @!@!@\nTLC threw an unexpected exception.`,
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "contradictory EC 2199 stats with later non-empty queue fails closed as non_empty_queue",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue."),
          toolMsg(2199, 0, "12 states generated, 6 distinct states found, 3 states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "non_empty_queue",
      expectedReason: "tlc_non_empty_queue",
    },
    {
      name: "quoted OutOfMemoryError inside trace state frame does NOT misclassify violation as OOM",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2121, 1, "The behavior up to this point is:"),
          toolMsg(2217, 4, '1: <Initial predicate>\nerr = "OutOfMemoryError"'),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "invariant_violation",
      expectedReason: "invariant_violation",
      expectedInvariant: "Safety",
    },
    {
      name: "HotSpot native memory allocation failure fails closed as oom",
      input: {
        code: 1,
        stdout: "",
        stderr: "# Native memory allocation (mmap) failed to map 1073741824 bytes for committing reserved memory.",
      },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "HotSpot malloc native memory allocation failure fails closed as oom",
      input: {
        code: 1,
        stdout: "",
        stderr: "# Native memory allocation (malloc) failed to allocate 32744 bytes for ChunkPool::allocate",
      },
      expectedKind: "oom",
      expectedReason: "tlc_oom",
    },
    {
      name: "invalid MP message kind (9) on EC 1000 after ok frames fails closed as unparsed",
      input: {
        code: 0,
        stdout: `${okFrames}\n${toolMsg(1000, 9, "corrupted kind")}`,
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "EC 2199 stats frame with extra trailing unparsed payload fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, 0 states left on queue.\nunexpected trailing payload"),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
          toolMsg(2186, 0, "Finished in 853ms at (2026-12-23)"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "competing EC 2110 invariant violation frames fail closed as mixed_error",
      input: {
        code: 12,
        stdout: [
          toolMsg(2110, 1, "Invariant Safety is violated."),
          toolMsg(2110, 1, "Invariant OtherInv is violated."),
          toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "competing EC 2108 and EC 2112 property violation frames fail closed as mixed_error",
      input: {
        code: 13,
        stdout: [
          toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
          toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "mixed_error",
      expectedReason: "tlc_mixed_error",
    },
    {
      name: "malformed STARTMSG 1000:x remnant after valid ok frames fails closed as unparsed",
      input: {
        code: 0,
        stdout: `${okFrames}\n@!@!@STARTMSG 1000:x @!@!@\nTLC threw an unexpected exception.\n@!@!@ENDMSG 1000 @!@!@`,
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
    {
      name: "corrupted comma-only states left on queue fails closed as unparsed",
      input: {
        code: 0,
        stdout: [
          toolMsg(2193, 0, "Model checking completed. No error has been found."),
          toolMsg(2199, 0, "10 states generated, 5 distinct states found, , states left on queue."),
          toolMsg(2194, 0, "The depth of the complete state graph search is 3."),
        ].join("\n"),
        stderr: "",
      },
      expectedKind: "tlc_output_unparsed",
      expectedReason: "tlc_output_unparsed",
    },
  ];

  for (const entry of matrix) {
    const verdict = classifyTlcResult(entry.input);
    assert.equal(verdict.kind, entry.expectedKind, `${entry.name}: kind`);
    assert.equal(verdict.reason, entry.expectedReason, `${entry.name}: reason`);
    if (entry.expectedInvariant !== undefined) {
      assert.equal(verdict.violatedInvariant, entry.expectedInvariant, `${entry.name}: invariant`);
    }
    if (entry.expectedProperty !== undefined) {
      assert.equal(verdict.violatedProperty, entry.expectedProperty, `${entry.name}: property`);
    }
    if (entry.expectedDurationMs !== undefined) {
      assert.equal(verdict.tlcDurationMs, entry.expectedDurationMs, `${entry.name}: durationMs`);
    }
    if (entry.expectedKind !== "invariant_violation") {
      assert.equal(
        matchesExpectedTlcViolation(verdict, {
          kind: "invariant_violation",
          name: "Safety",
          messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
        }),
        false,
        `${entry.name} must never match expected invariant_violation`,
      );
    }
    if (entry.expectedKind !== "property_violation") {
      assert.equal(
        matchesExpectedTlcViolation(verdict, {
          kind: "property_violation",
          name: "ClockStartsAtZero",
          messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL,
        }),
        false,
        `${entry.name} must never match expected property_violation`,
      );
    }
  }

  // Exact name + exact EC messageCode + validated trace match required for expected violations.
  const safetyViol = classifyTlcResult({
    code: 12,
    stdout: [
      toolMsg(2110, 1, "Invariant Safety is violated."),
      toolMsg(2121, 1, "The behavior up to this point is:"),
      toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
      toolMsg(2217, 4, "2: <q_step>\nx = 2"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    true,
  );
  const tracelessSafetyViol = classifyTlcResult({ code: 12, stdout: toolMsg(2110, 1, "Invariant Safety is violated."), stderr: "" });
  assert.equal(
    matchesExpectedTlcViolation(tracelessSafetyViol, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  const nonAssignmentTrace = classifyTlcResult({
    code: 12,
    stdout: [
      toolMsg(2110, 1, "Invariant Safety is violated."),
      toolMsg(2121, 1, "The behavior up to this point is:"),
      toolMsg(2217, 4, "1: <Initial predicate>\nclock == 29"),
      toolMsg(2217, 4, "2: <q_step>\nclock => 30"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(
    matchesExpectedTlcViolation(nonAssignmentTrace, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
    "non-assignment lines (clock == 29 / clock => 30) must not satisfy expected behavioral violation",
  );
  const singleStateBehaviorViol = classifyTlcResult({
    code: 12,
    stdout: [
      toolMsg(2110, 1, "Invariant Safety is violated."),
      toolMsg(2121, 1, "The behavior up to this point is:"),
      toolMsg(2217, 4, "1: <Initial predicate>\nclock = 0"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(
    matchesExpectedTlcViolation(singleStateBehaviorViol, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
    "1-state trace must not satisfy EC 2110 behavioral violation (requires predecessor + successor)",
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "invariant_violation",
      name: "Other",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "property_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  assert.equal(
    matchesExpectedTlcViolation(safetyViol, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL,
    }),
    false,
  );
  const temporalViol = classifyTlcResult({
    code: 13,
    stdout: [
      toolMsg(2116, 1, "Temporal property Liveness was violated."),
      toolMsg(2264, 1, "Counterexample trace follows:"),
      toolMsg(2217, 4, "1: <Initial predicate>\nx = 0"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(
    matchesExpectedTlcViolation(temporalViol, {
      kind: "property_violation",
      name: "Liveness",
      messageCode: EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
    }),
    true,
  );
  assert.ok(parseTlcToolStream("@!@!@ENDMSG 2193 @!@!@").malformedDetail !== null);
  assert.ok(parseTlcToolStream("@!@!@STARTMSG 2193:0 @!@!@\nhi\n@!@!@ENDMSG 2194 @!@!@").malformedDetail !== null);
  assert.ok(parseTlcToolStream(`${okFrames}\n@!@!@STARTMSG 1000:x @!@!@`).malformedDetail !== null);

  const unframedDepth = classifyTlcResult({
    code: 12,
    stdout: `${toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated.")}\nState 9:\nclock = 30`,
    stderr: "",
  });
  assert.equal(unframedDepth.counterexampleDepth, 0);
  assert.equal(mapClockReachVerdict(unframedDepth, "spec.qnt", [10, 30]).ok, false);
  const forgedDepth = classifyTlcResult({
    code: 12,
    stdout: `${toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated.")}\n${toolMsg(2217, 4, "999: garbage")}`,
    stderr: "",
  });
  assert.equal(forgedDepth.counterexampleDepth, 0);
  assert.equal(mapClockReachVerdict(forgedDepth, "spec.qnt", [10, 30]).ok, false);
  const nonStateBody = classifyTlcResult({
    code: 12,
    stdout: `${toolMsg(2110, 1, "Invariant Safety is violated.")}\n${toolMsg(2217, 4, "1: <Initial predicate>\nnot a state")}`,
    stderr: "",
  });
  assert.equal(nonStateBody.counterexampleDepth, 0);
  const emptyRhsBody = classifyTlcResult({
    code: 12,
    stdout: `${toolMsg(2110, 1, "Invariant Safety is violated.")}\n${toolMsg(2217, 4, "1: <Initial predicate>\nx =")}\n${toolMsg(2217, 4, "2: <q_step>\nx =")}`,
    stderr: "",
  });
  assert.equal(emptyRhsBody.counterexampleDepth, 0);
  assert.equal(
    matchesExpectedTlcViolation(nonStateBody, {
      kind: "invariant_violation",
      name: "Safety",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    }),
    false,
  );
  // Exit 151 config error with non-500x EC preserves EC from first error frame.
  const cfgErr = classifyTlcResult({ code: 151, stdout: toolMsg(2229, 1, "Configuration error."), stderr: "" });
  assert.equal(cfgErr.kind, "syntax_error");
  assert.equal(cfgErr.messageCode, 2229);
  const shortDepth = classifyTlcResult({
    code: 12,
    stdout: [
      toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated."),
      toolMsg(2217, 4, "1: <Initial predicate>\nclock = 0"),
      toolMsg(2217, 4, "2: <q_step>\nclock = 30"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(shortDepth.counterexampleDepth, 2);
  assert.equal(mapClockReachVerdict(shortDepth, "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");

  const qvOk = [
    "Model checking completed. No error has been found.",
    "4 states generated, 3 distinct states found, 0 states left on queue.",
    "The depth of the complete state graph search is 3.",
    "[ok] No violation found (1565ms).",
  ].join("\n");
  assert.equal(checkQuintVerifyWrapperStatus({ code: 0, stdout: qvOk, stderr: "" }).ok, true);
  assert.equal(checkQuintVerifyWrapperStatus({ code: 0, stdout: qvOk.replaceAll("\n", "\r\n"), stderr: "" }).ok, true);
  assert.equal(
    checkQuintVerifyWrapperStatus({ code: 0, stdout: qvOk.replace("0 states left on queue", "2 states left on queue"), stderr: "" }).reason,
    "tlc_non_empty_queue",
  );
  assert.equal(
    checkQuintVerifyWrapperStatus({
      code: 1,
      stdout: "Error: Deadlock reached.\nTLC threw an unexpected exception.",
      stderr: "",
    }).reason,
    "quint_verify_failed",
  );
  assert.equal(
    checkQuintVerifyWrapperStatus({
      code: 75,
      stdout: "Invariant Safety is violated.\nTLC threw an unexpected exception.",
      stderr: "",
    }).reason,
    "quint_verify_failed",
  );
});

test("clock schedule mappers isolate ClockStartsAtZero from reachability and edge proofs", () => {
  const okOut = [
    toolMsg(2193, 0, "Model checking completed. No error has been found."),
    toolMsg(2199, 0, "1 states generated, 1 distinct states found, 0 states left on queue."),
    toolMsg(2194, 0, "The depth of the complete state graph search is 1."),
  ].join("\n");
  const initFail = classifyTlcResult({
    code: 13,
    stdout: toolMsg(2108, 1, "Property ClockStartsAtZero is violated by the initial state:\nclock = 29"),
    stderr: "",
  });
  assert.equal(initFail.messageCode, EC_TLC_PROPERTY_VIOLATED_INITIAL);
  assert.equal(mapClockInitVerdict(initFail, "spec.qnt").reason, "clock_init_nonzero");
  const wrongEcInit = classifyTlcResult({
    code: 13,
    stdout: toolMsg(2112, 1, "Action property ClockStartsAtZero is violated."),
    stderr: "",
  });
  assert.equal(wrongEcInit.messageCode, EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR);
  assert.equal(mapClockInitVerdict(wrongEcInit, "spec.qnt").reason, "property_violation");
  assert.equal(mapClockInitVerdict(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }), "spec.qnt").ok, true);

  const fullReachOut = [
    toolMsg(2110, 1, "Invariant ClockScheduleNotReached is violated."),
    toolMsg(2217, 4, "1: <Initial predicate>\nclock = 0"),
    toolMsg(2217, 4, "2: <ClockEdgeStep>\nclock = 10"),
    toolMsg(2217, 4, "3: <ClockEdgeStep>\nclock = 30"),
  ].join("\n");
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 12, stdout: fullReachOut, stderr: "" }), "spec.qnt", [10, 30]).ok, true);
  assert.equal(
    mapClockReachVerdict(
      classifyTlcResult({ code: 12, stdout: toolMsg(2107, 1, "Invariant ClockScheduleNotReached is violated by the initial state:"), stderr: "" }),
      "spec.qnt",
      [10, 30],
    ).reason,
    "clock_schedule_mismatch",
  );
  assert.equal(mapClockReachVerdict(classifyTlcResult({ code: 0, stdout: okOut, stderr: "" }), "spec.qnt", [10, 30]).reason, "clock_schedule_mismatch");

  const edgeFail = classifyTlcResult({
    code: 13,
    stdout: [
      toolMsg(2112, 1, "Action property ClockEdgeProperty is violated."),
      toolMsg(2217, 4, "1: <Initial predicate>\nclock = 0"),
      toolMsg(2217, 4, "2: <q_step>\nclock = 29"),
    ].join("\n"),
    stderr: "",
  });
  assert.equal(mapClockEdgePropertyVerdict(edgeFail, "spec.qnt").reason, "clock_schedule_mismatch");
  const mixed = classifyTlcResult({
    code: 13,
    stdout: `${toolMsg(2112, 1, "Action property ClockEdgeProperty is violated.")}\n${toolMsg(1000, 1, "TLC threw an unexpected exception.")}`,
    stderr: "",
  });
  assert.equal(mapClockEdgePropertyVerdict(mixed, "spec.qnt").reason, "tlc_mixed_error");
});
