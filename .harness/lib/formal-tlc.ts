export type TlcVerdictKind =
  | "ok"
  | "invariant_violation"
  | "property_violation"
  | "deadlock"
  | "timeout"
  | "oom"
  | "syntax_error"
  | "runtime_error"
  | "non_empty_queue"
  | "mixed_error"
  | "bad_exit"
  | "unknown_exit"
  | "tlc_output_unparsed";

export interface TlcToolMessage {
  code: number;
  kind: number;
  body: string;
}

export interface TlcVerdict {
  kind: TlcVerdictKind;
  reason: string;
  detail: string;
  messageCode: number | null;
  violatedInvariant: string;
  violatedProperty: string;
  violatedAtInit: boolean;
  statesGenerated: number;
  distinctStates: number;
  statesLeftOnQueue: number | null;
  depth: number;
  counterexampleDepth: number;
  tlcDurationMs: number;
  framed: boolean;
}

export interface TlcProcessInput {
  code: number | null;
  stdout: string;
  stderr: string;
  timedOut?: boolean;
}

export interface TlcExpectedViolation {
  kind: "invariant_violation" | "property_violation";
  name: string;
  messageCode: number;
}

// Pinned TLC2 (Apalache 0.62.4 / tla2tools) exit codes from tlc2.output.EC$ExitStatus.
export const TLC_EXIT_SUCCESS = 0;
export const TLC_EXIT_VIOLATION_DEADLOCK = 11;
export const TLC_EXIT_VIOLATION_SAFETY = 12;
export const TLC_EXIT_VIOLATION_LIVENESS = 13;
const EXIT_FAILURE_SPEC_EVAL = 75;
const EXIT_FAILURE_SAFETY_EVAL = 76;
const EXIT_FAILURE_LIVENESS_EVAL = 77;
const EXIT_ERROR_SPEC_PARSE = 150;
const EXIT_ERROR_CONFIG_PARSE = 151;
const EXIT_ERROR_SYSTEM = 153;
const EXIT_ERROR_GENERIC = 255;

// Pinned TLC2 message codes from tlc2.output.EC and message kinds from tlc2.output.MP.
const MP_ERROR = 1;
const MP_TLCBUG = 2;
const VALID_MP_KINDS = new Set<number>([0, 1, 2, 3, 4]);

export const EC_GENERAL = 1000;
export const EC_SYSTEM_OUT_OF_MEMORY = 1001;
export const EC_SYSTEM_OUT_OF_MEMORY_TOO_MANY_INIT = 1002;
export const EC_SYSTEM_OUT_OF_MEMORY_LIVENESS = 1003;
const EC_SYSTEM_STACK_OVERFLOW = 1005;
export const EC_TLC_INVARIANT_VIOLATED_INITIAL = 2107;
export const EC_TLC_PROPERTY_VIOLATED_INITIAL = 2108;
export const EC_TLC_INVARIANT_VIOLATED_BEHAVIOR = 2110;
const EC_TLC_INVARIANT_EVALUATION_FAILED = 2111;
export const EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR = 2112;
const EC_TLC_ACTION_PROPERTY_EVALUATION_FAILED = 2113;
export const EC_TLC_DEADLOCK_REACHED = 2114;
export const EC_TLC_TEMPORAL_PROPERTY_VIOLATED = 2116;
const EC_TLC_BEHAVIOR_UP_TO_THIS_POINT = 2121;
const EC_TLC_BACK_TO_STATE = 2122;
const EC_TLC_FINISHED = 2186;
const EC_TLC_SUCCESS = 2193;
const EC_TLC_SEARCH_DEPTH = 2194;
const EC_TLC_STATS = 2199;
const EC_TLC_STATE_PRINT2 = 2217;
const EC_TLC_COUNTER_EXAMPLE = 2264;
const EC_TLC_PARSING_FAILED = 3002;

const TLC_OOM_CODES = new Set<number>([
  EC_SYSTEM_OUT_OF_MEMORY,
  EC_SYSTEM_OUT_OF_MEMORY_TOO_MANY_INIT,
  EC_SYSTEM_OUT_OF_MEMORY_LIVENESS,
]);

const TLC_SYNTAX_CODES = new Set<number>([
  EC_TLC_PARSING_FAILED,
  5001,
  5002,
  5003,
  5004,
  5005,
  5006,
  5007,
]);

const TLC_EVAL_RUNTIME_CODES = new Set<number>([
  EC_GENERAL,
  EC_SYSTEM_STACK_OVERFLOW,
  EC_TLC_INVARIANT_EVALUATION_FAILED,
  EC_TLC_ACTION_PROPERTY_EVALUATION_FAILED,
]);

const TLC_VIOLATION_TRACE_COMPANIONS = new Set<number>([
  EC_TLC_BEHAVIOR_UP_TO_THIS_POINT,
  EC_TLC_BACK_TO_STATE,
  EC_TLC_COUNTER_EXAMPLE,
]);

const TLC_INIT_VIOLATION_COMPANIONS = new Set<number>([]);

const TLC_BEHAVIOR_VIOLATION_COMPANIONS = new Set<number>([
  EC_TLC_BEHAVIOR_UP_TO_THIS_POINT,
  EC_TLC_BACK_TO_STATE,
]);

const TLC_TEMPORAL_VIOLATION_COMPANIONS = new Set<number>([
  EC_TLC_BEHAVIOR_UP_TO_THIS_POINT,
  EC_TLC_BACK_TO_STATE,
  EC_TLC_COUNTER_EXAMPLE,
]);

// Match genuine JVM / HotSpot OOM diagnostics (not arbitrary quoted spec state values inside framed trace states).
const JVM_OOM_LINE_PATTERN =
  /^(?:Exception in thread "[^"]*"\s+|Caused by:\s+|#\s+)?(?:java\.lang\.OutOfMemoryError(?::[^\r\n]*)?|Terminating due to java\.lang\.OutOfMemoryError|Native memory allocation \([^)]+\) failed to (?:map|allocate) .*|Error occurred during initialization of VM.*(?:Could not reserve enough space|OutOfMemoryError)|Could not reserve enough space for .*heap|.*:\s*java\.lang\.OutOfMemoryError\b.*|.*Java heap space\s*$|.*GC overhead limit exceeded\s*$|.*unable to create native thread.*)/m;

function firstLine(value: string): string {
  const line = value.split(/\r?\n/).find((entry) => entry.trim().length > 0) ?? "";
  return line.trim();
}

function parseStrictCount(value: string): number | null {
  if (!/^\d{1,3}(?:,\d{3})*$|^\d+$/.test(value)) return null;
  const parsed = Number(value.replaceAll(",", ""));
  return Number.isSafeInteger(parsed) && parsed >= 0 ? parsed : null;
}

export function extractTlaModule(stdout: string): { name: string; code: string } | null {
  const start = /^-+\s*MODULE\s+([A-Za-z0-9_]+)\s*-+\s*$/m.exec(stdout);
  if (!start || start.index === undefined) return null;
  const tail = stdout.slice(start.index);
  const end = /^={10,}\s*$/m.exec(tail);
  const code = end ? `${tail.slice(0, end.index + end[0].length)}\n` : tail;
  return { name: start[1] ?? "", code };
}

export function appendTlaDefinitions(moduleCode: string, extraDefs: string): string {
  const end = /^={10,}\s*$/m.exec(moduleCode);
  if (!end || end.index === undefined) return `${moduleCode}\n${extraDefs}\n`;
  return `${moduleCode.slice(0, end.index)}\n${extraDefs}\n${moduleCode.slice(end.index)}`;
}

export function buildClockEdgeDisjunction(declaredTicks: readonly number[]): string {
  const schedule = [0, ...declaredTicks];
  const edges: string[] = [];
  for (let index = 0; index < schedule.length - 1; index += 1) {
    edges.push(`(clock = ${String(schedule[index])} /\\ clock' = ${String(schedule[index + 1])})`);
  }
  return edges.join(" \\/ ");
}

export function buildClockTlaDefs(declaredTicks: readonly number[], includeReachability: boolean): string {
  const edgeDisj = buildClockEdgeDisjunction(declaredTicks);
  const maxTick = declaredTicks[declaredTicks.length - 1] ?? 0;
  const lines = [
    "ClockStartsAtZero == clock = 0",
    "ClockInitStep == q_step /\\ FALSE",
    `ClockEdgeProperty == [][clock' = clock \\/ ${edgeDisj}]_clock`,
  ];
  if (includeReachability) {
    lines.push(`ClockEdgeStep == q_step /\\ (${edgeDisj})`);
    lines.push(`ClockScheduleNotReached == clock /= ${String(maxTick)}`);
  }
  return lines.join("\n");
}

function mapClockPropertyFailure(
  verdict: TlcVerdict,
  specRel: string,
  options: { allowInit?: boolean; allowEdge?: boolean },
): { ok: false; reason: string; detail: string } | null {
  if (
    options.allowInit &&
    matchesExpectedTlcViolation(verdict, {
      kind: "property_violation",
      name: "ClockStartsAtZero",
      messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL,
    })
  ) {
    return {
      ok: false,
      reason: "clock_init_nonzero",
      detail: `${specRel}: initial state violated ClockStartsAtZero (${verdict.detail})`,
    };
  }
  if (
    options.allowEdge &&
    matchesExpectedTlcViolation(verdict, {
      kind: "property_violation",
      name: "ClockEdgeProperty",
      messageCode: EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
    })
  ) {
    return {
      ok: false,
      reason: "clock_schedule_mismatch",
      detail: `${specRel}: production step violated ClockEdgeProperty (${verdict.detail})`,
    };
  }
  return null;
}

export function mapClockInitVerdict(
  verdict: TlcVerdict,
  specRel: string,
): { ok: boolean; reason: string; detail: string } {
  const mapped = mapClockPropertyFailure(verdict, specRel, { allowInit: true });
  if (mapped) return mapped;
  if (verdict.kind === "ok") return { ok: true, reason: "", detail: "" };
  return {
    ok: false,
    reason: verdict.reason,
    detail: `${specRel}: initial clock proof failed (${verdict.detail})`,
  };
}

export function mapClockReachVerdict(
  verdict: TlcVerdict,
  specRel: string,
  declaredTicks: readonly number[],
): { ok: boolean; reason: string; detail: string } {
  const expectedDepth = declaredTicks.length + 1;
  if (
    matchesExpectedTlcViolation(verdict, {
      kind: "invariant_violation",
      name: "ClockScheduleNotReached",
      messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
    })
  ) {
    if (verdict.counterexampleDepth < expectedDepth) {
      return {
        ok: false,
        reason: "clock_schedule_mismatch",
        detail: `${specRel}: reached MaxClock without traversing 0->${declaredTicks.join("->")} (depth=${String(verdict.counterexampleDepth)})`,
      };
    }
    return { ok: true, reason: "", detail: "" };
  }
  if (
    matchesExpectedTlcViolation(verdict, {
      kind: "invariant_violation",
      name: "ClockScheduleNotReached",
      messageCode: EC_TLC_INVARIANT_VIOLATED_INITIAL,
    })
  ) {
    return {
      ok: false,
      reason: "clock_schedule_mismatch",
      detail: `${specRel}: reached MaxClock in initial state without traversing 0->${declaredTicks.join("->")}`,
    };
  }
  if (verdict.kind === "ok") {
    return {
      ok: false,
      reason: "clock_schedule_mismatch",
      detail: `${specRel}: production step did not traverse 0->${declaredTicks.join("->")}`,
    };
  }
  return {
    ok: false,
    reason: verdict.reason,
    detail: `${specRel}: clock reachability failed (${verdict.detail})`,
  };
}

export function mapClockEdgePropertyVerdict(
  verdict: TlcVerdict,
  specRel: string,
): { ok: boolean; reason: string; detail: string } {
  const mapped = mapClockPropertyFailure(verdict, specRel, { allowInit: true, allowEdge: true });
  if (mapped) return mapped;
  if (verdict.kind === "ok") return { ok: true, reason: "", detail: "" };
  return {
    ok: false,
    reason: verdict.reason,
    detail: `${specRel}: clock edge verification failed (${verdict.detail})`,
  };
}

export function parseTlcDurationMs(output: string): number {
  const msMatch = /Finished in (\d+)ms\b/.exec(output);
  if (msMatch) return Number(msMatch[1] ?? "0");
  const hmsMatch = /Finished in (?:(\d+)h )?(?:(\d+)min )?(\d+)s\b/.exec(output);
  if (!hmsMatch) return 0;
  const hours = Number(hmsMatch[1] ?? "0");
  const minutes = Number(hmsMatch[2] ?? "0");
  const seconds = Number(hmsMatch[3] ?? "0");
  return (hours * 3600 + minutes * 60 + seconds) * 1000;
}

export function formatTlcDuration(tlcDurationMs: number): string {
  if (tlcDurationMs <= 0) return "0s";
  if (tlcDurationMs < 1000) return `${String(tlcDurationMs)}ms`;
  const seconds = tlcDurationMs / 1000;
  return Number.isInteger(seconds) ? `${String(seconds)}s` : `${seconds.toFixed(3).replace(/\.?0+$/, "")}s`;
}

export interface ParsedTlcToolStream {
  messages: TlcToolMessage[];
  malformedDetail: string | null;
  unframedText: string;
}

// Strictly parse `@!@!@STARTMSG <code>:<kind> @!@!@ ... @!@!@ENDMSG <code> @!@!@` frames.
// Rejects unterminated, nested, mismatched-code, stray ENDMSG, or any remaining malformed `@!@!@`
// delimiter so truncated or corrupted markers can never be silently dropped.
export function parseTlcToolStream(output: string): ParsedTlcToolStream {
  const messages: TlcToolMessage[] = [];
  const unframedParts: string[] = [];
  const markerPattern = /@!@!@(STARTMSG (\d+):(\d+)|ENDMSG (\d+)) @!@!@/g;
  let open: { code: number; kind: number; bodyStart: number } | null = null;
  let lastIndex = 0;

  for (const match of output.matchAll(markerPattern)) {
    const idx = match.index ?? 0;
    const isStart = match[2] !== undefined;
    if (isStart) {
      if (open !== null) {
        return {
          messages,
          malformedDetail: `nested or unterminated STARTMSG ${String(open.code)} before STARTMSG ${String(match[2])}`,
          unframedText: unframedParts.join("\n"),
        };
      }
      if (idx > lastIndex) unframedParts.push(output.slice(lastIndex, idx));
      open = {
        code: Number(match[2]),
        kind: Number(match[3]),
        bodyStart: idx + match[0].length,
      };
      lastIndex = idx + match[0].length;
    } else {
      const endCode = Number(match[4]);
      if (open === null) {
        return {
          messages,
          malformedDetail: `stray ENDMSG ${String(endCode)} without matching STARTMSG`,
          unframedText: unframedParts.join("\n"),
        };
      }
      if (open.code !== endCode) {
        return {
          messages,
          malformedDetail: `mismatched ENDMSG ${String(endCode)} for STARTMSG ${String(open.code)}`,
          unframedText: unframedParts.join("\n"),
        };
      }
      messages.push({
        code: open.code,
        kind: open.kind,
        body: output.slice(open.bodyStart, idx).trim(),
      });
      open = null;
      lastIndex = idx + match[0].length;
    }
  }

  if (open !== null) {
    return {
      messages,
      malformedDetail: `unterminated STARTMSG ${String(open.code)}:${String(open.kind)}`,
      unframedText: unframedParts.join("\n"),
    };
  }
  if (lastIndex < output.length) unframedParts.push(output.slice(lastIndex));
  const unframedText = unframedParts.join("\n");
  if (/@!@!@/.test(unframedText) || messages.some((entry) => /@!@!@/.test(entry.body))) {
    return {
      messages,
      malformedDetail: "malformed or unclosed @!@!@ framing marker",
      unframedText,
    };
  }
  const invalidKind = messages.find((entry) => !VALID_MP_KINDS.has(entry.kind));
  if (invalidKind) {
    return {
      messages,
      malformedDetail: `invalid MP message kind ${String(invalidKind.kind)} on EC ${String(invalidKind.code)}`,
      unframedText,
    };
  }
  return { messages, malformedDetail: null, unframedText };
}

// Direct TLC counterexample depth is derived exclusively from validated, consecutive 1..N
// EC 2217 state frames with MP kind=4 and non-empty structured state bodies.
// Returns 0 if any state frame is missing, malformed, out-of-order, or empty.
function parseFramedCounterexampleDepth(messages: readonly TlcToolMessage[]): number {
  const stateFrames = messages.filter((entry) => entry.code === EC_TLC_STATE_PRINT2);
  if (stateFrames.length === 0) return 0;
  let expectedIndex = 1;
  for (const frame of stateFrames) {
    if (frame.kind !== 4) return 0;
    const match = /^(\d+):\s*<[^>]+>\r?\n[\s\S]*\S[\s\S]*$/.exec(frame.body);
    if (!match) return 0;
    const stateNum = Number(match[1]);
    if (stateNum !== expectedIndex) return 0;
    expectedIndex += 1;
  }
  return stateFrames.length;
}

function isErrorFrame(message: TlcToolMessage): boolean {
  return message.kind === MP_ERROR || message.kind === MP_TLCBUG;
}

function hasOtherErrorFrames(messages: readonly TlcToolMessage[], allowedCodes: ReadonlySet<number>): TlcToolMessage | undefined {
  return messages.find((entry) => isErrorFrame(entry) && !allowedCodes.has(entry.code));
}

function hasOomSignal(
  messages: readonly TlcToolMessage[],
  stderr: string,
  unframedText: string,
): { oom: boolean; frame?: TlcToolMessage } {
  const oomFrame = messages.find((entry) => TLC_OOM_CODES.has(entry.code));
  if (oomFrame) return { oom: true, frame: oomFrame };
  if (JVM_OOM_LINE_PATTERN.test(stderr) || JVM_OOM_LINE_PATTERN.test(unframedText)) {
    return { oom: true };
  }
  return { oom: false };
}

function parseSingleStats(statsMsg: TlcToolMessage): {
  statesGenerated: number;
  distinctStates: number;
  statesLeftOnQueue: number;
} | null {
  const match =
    /^(\d+(?:,\d{3})*) states generated,\s*(\d+(?:,\d{3})*) distinct states found,\s*(\d+(?:,\d{3})*) states left on queue\.$/.exec(
      statsMsg.body.trim(),
    );
  if (!match) return null;
  const statesGenerated = parseStrictCount(match[1] ?? "");
  const distinctStates = parseStrictCount(match[2] ?? "");
  const statesLeftOnQueue = parseStrictCount(match[3] ?? "");
  if (statesGenerated === null || distinctStates === null || statesLeftOnQueue === null) return null;
  return { statesGenerated, distinctStates, statesLeftOnQueue };
}

function parseTerminalStats(messages: readonly TlcToolMessage[]): {
  statesGenerated: number;
  distinctStates: number;
  statesLeftOnQueue: number | null;
  anyNonEmptyQueue: boolean;
} {
  const statFrames = messages.filter((entry) => entry.code === EC_TLC_STATS);
  if (statFrames.length === 0) {
    return { statesGenerated: 0, distinctStates: 0, statesLeftOnQueue: null, anyNonEmptyQueue: false };
  }
  let anyNonEmptyQueue = false;
  let lastParsed = { statesGenerated: 0, distinctStates: 0, statesLeftOnQueue: 0 };
  for (const frame of statFrames) {
    const parsed = parseSingleStats(frame);
    if (!parsed) {
      return { statesGenerated: 0, distinctStates: 0, statesLeftOnQueue: null, anyNonEmptyQueue };
    }
    if (parsed.statesLeftOnQueue !== 0) anyNonEmptyQueue = true;
    lastParsed = parsed;
  }
  return { ...lastParsed, anyNonEmptyQueue };
}

function hasCleanSuccessFrame(messages: readonly TlcToolMessage[]): boolean {
  const successFrames = messages.filter((entry) => entry.code === EC_TLC_SUCCESS);
  return (
    successFrames.length > 0 &&
    successFrames.every((frame) => /Model checking completed\.\s*No error has been found\./.test(frame.body))
  );
}

function detailFromFrame(message: TlcToolMessage | undefined, fallback: string): string {
  if (message) {
    const line = firstLine(message.body);
    return line ? `EC ${String(message.code)}: ${line}` : `EC ${String(message.code)}`;
  }
  return fallback;
}

// Pure fail-closed classifier over pinned TLC2 `-tool` structured message frames and exit status.
// Positive pass (`kind === "ok"`) requires ALL of:
//   - timedOut !== true
//   - exit code === 0
//   - well-formed framed `-tool` output (non-empty frames, zero malformed/unterminated/stray `@!@!@` markers)
//   - zero error/bug frames (kind 1 or 2) and zero OOM signals
//   - EC 2193 clean completion frame ("Model checking completed. No error has been found.")
//   - EC 2199 stats frame(s) with valid integer counts and `0 states left on queue.` (queue-exhaustion applies
//     strictly to clean completion; TLC legitimately halts BFS on counterexamples with remaining queued states)
//   - EC 2194 search depth frame
export function classifyTlcResult(result: TlcProcessInput): TlcVerdict {
  const output = `${result.stdout}\n${result.stderr}`;
  const stream = parseTlcToolStream(output);
  const messages = stream.messages;
  const framed = messages.length > 0 && stream.malformedDetail === null;
  const lastByCode = (code: number): TlcToolMessage | undefined => {
    for (let index = messages.length - 1; index >= 0; index -= 1) {
      if (messages[index]?.code === code) return messages[index];
    }
    return undefined;
  };
  const finishedBody = lastByCode(EC_TLC_FINISHED)?.body ?? output;
  const tlcDurationMs = parseTlcDurationMs(finishedBody);
  const counterexampleDepth = parseFramedCounterexampleDepth(messages);
  const stats = parseTerminalStats(messages);
  const depthMsg = lastByCode(EC_TLC_SEARCH_DEPTH);
  const depthMatch = depthMsg ? /The depth of the complete state graph search is (\d+)\./.exec(depthMsg.body) : null;
  const depth = depthMatch ? Number(depthMatch[1] ?? "0") : 0;

  const base: TlcVerdict = {
    kind: "tlc_output_unparsed",
    reason: "tlc_output_unparsed",
    detail: "",
    messageCode: null,
    violatedInvariant: "",
    violatedProperty: "",
    violatedAtInit: false,
    statesGenerated: stats.statesGenerated,
    distinctStates: stats.distinctStates,
    statesLeftOnQueue: stats.statesLeftOnQueue,
    depth,
    counterexampleDepth,
    tlcDurationMs,
    framed,
  };

  if (result.timedOut) {
    return {
      ...base,
      kind: "timeout",
      reason: "tlc_timeout",
      detail: firstLine(result.stderr || result.stdout) || "TLC timed out",
    };
  }

  // OOM takes precedence over unframed / exit checks because JVM OOM may crash before printing -tool frames.
  // Only structured TLC OOM codes (EC 1001-1003) or unframed/stderr JVM OOM diagnostic lines count as OOM
  // (never quoted spec state strings inside trace frames).
  const oomCheck = hasOomSignal(messages, result.stderr, stream.unframedText);
  if (oomCheck.oom) {
    if (result.code === TLC_EXIT_SUCCESS) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: oomCheck.frame?.code ?? null,
        detail: `exit 0 with OOM signal: ${detailFromFrame(oomCheck.frame, firstLine(result.stderr || stream.unframedText))}`,
      };
    }
    return {
      ...base,
      kind: "oom",
      reason: "tlc_oom",
      messageCode: oomCheck.frame?.code ?? null,
      detail: detailFromFrame(oomCheck.frame, firstLine(result.stderr || stream.unframedText) || `TLC OOM (exit ${String(result.code)})`),
    };
  }

  if (stream.malformedDetail !== null) {
    return {
      ...base,
      kind: "tlc_output_unparsed",
      reason: "tlc_output_unparsed",
      detail: `malformed TLC -tool framing (exit ${String(result.code)}): ${stream.malformedDetail}`,
    };
  }

  if (!framed) {
    if (result.code !== TLC_EXIT_SUCCESS && result.code !== null && output.trim() === "") {
      return {
        ...base,
        kind: "unknown_exit",
        reason: "tlc_unknown_exit",
        detail: `TLC exited ${String(result.code)} with no output`,
      };
    }
    return {
      ...base,
      kind: "tlc_output_unparsed",
      reason: "tlc_output_unparsed",
      detail: `unframed TLC output (exit ${String(result.code)}): ${firstLine(output) || "empty"}`,
    };
  }

  const cleanSuccess = hasCleanSuccessFrame(messages);

  if (result.code === TLC_EXIT_SUCCESS) {
    const errFrame = messages.find(isErrorFrame);
    if (errFrame) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: errFrame.code,
        detail: `exit 0 with error frame ${detailFromFrame(errFrame, "")}`,
      };
    }
    if (!cleanSuccess || stats.statesLeftOnQueue === null || !depthMatch) {
      return {
        ...base,
        kind: "tlc_output_unparsed",
        reason: "tlc_output_unparsed",
        detail: firstLine(output) || "TLC exited 0 without positive completion proof",
      };
    }
    if (stats.statesLeftOnQueue !== 0 || stats.anyNonEmptyQueue) {
      return {
        ...base,
        kind: "non_empty_queue",
        reason: "tlc_non_empty_queue",
        messageCode: EC_TLC_STATS,
        detail: `TLC exited 0 with non-empty state queue (terminal=${String(stats.statesLeftOnQueue)})`,
      };
    }
    return {
      ...base,
      kind: "ok",
      reason: "",
      detail: "",
      messageCode: EC_TLC_SUCCESS,
    };
  }

  // Success message paired with any non-zero exit code is always a distinct bad_exit failure.
  if (cleanSuccess) {
    return {
      ...base,
      kind: "bad_exit",
      reason: "tlc_bad_exit",
      messageCode: EC_TLC_SUCCESS,
      detail: `TLC reported completion success with non-zero exit ${String(result.code)}`,
    };
  }

  // Deadlock: requires exit 11 + EC 2114 and zero unexpected error frames.
  const deadlockMsgs = messages.filter((entry) => entry.code === EC_TLC_DEADLOCK_REACHED);
  const deadlockMsg = deadlockMsgs[0];
  if (result.code === TLC_EXIT_VIOLATION_DEADLOCK && deadlockMsg) {
    const allowed = new Set<number>([EC_TLC_DEADLOCK_REACHED, ...TLC_BEHAVIOR_VIOLATION_COMPANIONS]);
    const extraErr = hasOtherErrorFrames(messages, allowed);
    if (extraErr || deadlockMsgs.length > 1) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: extraErr?.code ?? EC_TLC_DEADLOCK_REACHED,
        detail: extraErr ? `deadlock mixed with ${detailFromFrame(extraErr, "")}` : "multiple deadlock frames",
      };
    }
    return {
      ...base,
      kind: "deadlock",
      reason: "deadlock",
      messageCode: EC_TLC_DEADLOCK_REACHED,
      detail: "TLC reported a deadlock with deadlock checking enabled",
    };
  }

  // Safety / invariant violation: requires exit 12 + exactly ONE primary EC 2107/2110 frame,
  // named invariant, and zero unexpected error frames.
  const invMsgs = messages.filter(
    (entry) => entry.code === EC_TLC_INVARIANT_VIOLATED_INITIAL || entry.code === EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
  );
  const initInvMsg = invMsgs.find((entry) => entry.code === EC_TLC_INVARIANT_VIOLATED_INITIAL);
  const stepInvMsg = invMsgs.find((entry) => entry.code === EC_TLC_INVARIANT_VIOLATED_BEHAVIOR);
  if (result.code === TLC_EXIT_VIOLATION_SAFETY && invMsgs.length > 0) {
    const primary = invMsgs[0]!;
    const companions =
      primary.code === EC_TLC_INVARIANT_VIOLATED_INITIAL ? TLC_INIT_VIOLATION_COMPANIONS : TLC_BEHAVIOR_VIOLATION_COMPANIONS;
    const allowed = new Set<number>([primary.code, ...companions]);
    const extraErr = hasOtherErrorFrames(messages, allowed);
    if (extraErr || invMsgs.length > 1) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: extraErr?.code ?? invMsgs[1]?.code ?? primary.code,
        detail: extraErr
          ? `invariant violation mixed with ${detailFromFrame(extraErr, "")}`
          : `multiple invariant violation frames (${String(invMsgs.length)})`,
      };
    }
    if (primary.code === EC_TLC_INVARIANT_VIOLATED_INITIAL) {
      const match = /^Invariant (\S+) is violated by the initial state:?/.exec(primary.body);
      if (match && match[1]) {
        return {
          ...base,
          kind: "invariant_violation",
          reason: "invariant_violation",
          messageCode: EC_TLC_INVARIANT_VIOLATED_INITIAL,
          violatedInvariant: match[1],
          violatedAtInit: true,
          detail: `violated=${match[1]} (initial state)`,
        };
      }
    }
    if (primary.code === EC_TLC_INVARIANT_VIOLATED_BEHAVIOR) {
      const match = /^Invariant (\S+) is violated\.?/.exec(primary.body);
      if (match && match[1]) {
        return {
          ...base,
          kind: "invariant_violation",
          reason: "invariant_violation",
          messageCode: EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
          violatedInvariant: match[1],
          detail: `violated=${match[1]}`,
        };
      }
    }
    return {
      ...base,
      kind: "tlc_output_unparsed",
      reason: "tlc_output_unparsed",
      messageCode: primary.code,
      detail: `exit 12 invariant frame missing invariant name: ${firstLine(primary.body)}`,
    };
  }

  // Property violation: requires exit 13 + exactly ONE primary EC 2108/2112/2116 frame,
  // named property, and zero unexpected error frames.
  const propMsgs = messages.filter(
    (entry) =>
      entry.code === EC_TLC_PROPERTY_VIOLATED_INITIAL ||
      entry.code === EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR ||
      entry.code === EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
  );
  const initPropMsg = propMsgs.find((entry) => entry.code === EC_TLC_PROPERTY_VIOLATED_INITIAL);
  const actionPropMsg = propMsgs.find((entry) => entry.code === EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR);
  const temporalPropMsg = propMsgs.find((entry) => entry.code === EC_TLC_TEMPORAL_PROPERTY_VIOLATED);
  if (result.code === TLC_EXIT_VIOLATION_LIVENESS && propMsgs.length > 0) {
    const primary = propMsgs[0]!;
    const companions =
      primary.code === EC_TLC_PROPERTY_VIOLATED_INITIAL
        ? TLC_INIT_VIOLATION_COMPANIONS
        : primary.code === EC_TLC_TEMPORAL_PROPERTY_VIOLATED
          ? TLC_TEMPORAL_VIOLATION_COMPANIONS
          : TLC_BEHAVIOR_VIOLATION_COMPANIONS;
    const allowed = new Set<number>([primary.code, ...companions]);
    const extraErr = hasOtherErrorFrames(messages, allowed);
    if (extraErr || propMsgs.length > 1) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: extraErr?.code ?? propMsgs[1]?.code ?? primary.code,
        detail: extraErr
          ? `property violation mixed with ${detailFromFrame(extraErr, "")}`
          : `multiple property violation frames (${String(propMsgs.length)})`,
      };
    }
    if (primary.code === EC_TLC_PROPERTY_VIOLATED_INITIAL) {
      const match = /^Property (\S+) is violated by the initial state:?/.exec(primary.body);
      if (match && match[1]) {
        return {
          ...base,
          kind: "property_violation",
          reason: "property_violation",
          messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL,
          violatedProperty: match[1],
          violatedAtInit: true,
          detail: `property=${match[1]} violated by initial state`,
        };
      }
    }
    if (primary.code === EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR) {
      const match = /^Action property (\S+) is violated\.?/.exec(primary.body);
      if (match && match[1]) {
        return {
          ...base,
          kind: "property_violation",
          reason: "property_violation",
          messageCode: EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
          violatedProperty: match[1],
          detail: `property=${match[1]} violated`,
        };
      }
    }
    if (primary.code === EC_TLC_TEMPORAL_PROPERTY_VIOLATED) {
      const match = /^Temporal property (\S+) was violated\.?/.exec(primary.body);
      if (match && match[1]) {
        return {
          ...base,
          kind: "property_violation",
          reason: "property_violation",
          messageCode: EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
          violatedProperty: match[1],
          detail: `property=${match[1]} violated`,
        };
      }
    }
    return {
      ...base,
      kind: "tlc_output_unparsed",
      reason: "tlc_output_unparsed",
      messageCode: primary.code,
      detail: `exit 13 property frame missing property name: ${firstLine(primary.body)}`,
    };
  }

  // Violation frames paired with an unexpected exit code or mixed with other error frames (e.g. EC 1000).
  if (initInvMsg || stepInvMsg || initPropMsg || actionPropMsg || temporalPropMsg || deadlockMsg) {
    const allowedViolationCodes = new Set<number>([
      EC_TLC_INVARIANT_VIOLATED_INITIAL,
      EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
      EC_TLC_PROPERTY_VIOLATED_INITIAL,
      EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
      EC_TLC_TEMPORAL_PROPERTY_VIOLATED,
      EC_TLC_DEADLOCK_REACHED,
      ...TLC_VIOLATION_TRACE_COMPANIONS,
    ]);
    const extraErr = messages.find((entry) => isErrorFrame(entry) && !allowedViolationCodes.has(entry.code));
    if (extraErr) {
      return {
        ...base,
        kind: "mixed_error",
        reason: "tlc_mixed_error",
        messageCode: extraErr.code,
        detail: `exit ${String(result.code)} violation frame mixed with ${detailFromFrame(extraErr, "")}`,
      };
    }
    return {
      ...base,
      kind: "bad_exit",
      reason: "tlc_bad_exit",
      messageCode: (initInvMsg ?? stepInvMsg ?? initPropMsg ?? actionPropMsg ?? temporalPropMsg ?? deadlockMsg)?.code ?? null,
      detail: `violation frame paired with mismatched exit code ${String(result.code)}`,
    };
  }

  // Syntax / SANY / config parse errors (exit 150 / 151 or EC 3002 / 5001-5007).
  const syntaxFrame = messages.find((entry) => TLC_SYNTAX_CODES.has(entry.code));
  if (result.code === EXIT_ERROR_SPEC_PARSE || result.code === EXIT_ERROR_CONFIG_PARSE || syntaxFrame) {
    return {
      ...base,
      kind: "syntax_error",
      reason: "tlc_syntax_error",
      messageCode: syntaxFrame?.code ?? null,
      detail: detailFromFrame(syntaxFrame, `TLC syntax/config error (exit ${String(result.code)})`),
    };
  }

  // Runtime / evaluation / system errors (exit 75, 76, 77, 153, 255 or EC 1000 / 1005 / 2111 / 2113).
  const evalErrFrame = messages.find((entry) => TLC_EVAL_RUNTIME_CODES.has(entry.code));
  const errFrame = evalErrFrame ?? messages.find(isErrorFrame);
  if (
    result.code === EXIT_FAILURE_SPEC_EVAL ||
    result.code === EXIT_FAILURE_SAFETY_EVAL ||
    result.code === EXIT_FAILURE_LIVENESS_EVAL ||
    result.code === EXIT_ERROR_SYSTEM ||
    result.code === EXIT_ERROR_GENERIC ||
    evalErrFrame !== undefined
  ) {
    return {
      ...base,
      kind: "runtime_error",
      reason: "tlc_runtime_error",
      messageCode: errFrame?.code ?? null,
      detail: detailFromFrame(errFrame, `TLC runtime error (exit ${String(result.code)})`),
    };
  }

  // Unknown exit code (neither known clean completion, violation, syntax, runtime, nor OOM).
  return {
    ...base,
    kind: "unknown_exit",
    reason: "tlc_unknown_exit",
    messageCode: errFrame?.code ?? null,
    detail: `TLC exited with unknown status ${String(result.code)}${errFrame ? ` (${detailFromFrame(errFrame, "")})` : ""}`,
  };
}

// Strict matcher for expected violations (e.g. must-fail fixtures, clock proofs, and mutant kills).
// Returns true ONLY when the verdict is a clean, unmixed violation whose kind, exact EC message code,
// and exact property/invariant symbol name all match.
export function matchesExpectedTlcViolation(verdict: TlcVerdict, expected: TlcExpectedViolation): boolean {
  if (verdict.kind !== expected.kind) return false;
  if (verdict.messageCode !== expected.messageCode) return false;
  const requiresBehaviorTrace =
    expected.messageCode === EC_TLC_INVARIANT_VIOLATED_BEHAVIOR ||
    expected.messageCode === EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR ||
    expected.messageCode === EC_TLC_TEMPORAL_PROPERTY_VIOLATED;
  if (requiresBehaviorTrace && verdict.counterexampleDepth < 1) return false;
  if (expected.kind === "invariant_violation") {
    return verdict.violatedInvariant === expected.name && expected.name.length > 0;
  }
  return verdict.violatedProperty === expected.name && expected.name.length > 0;
}

// Auxiliary wrapper status check for `quint verify --backend=tlc` (which does not emit TLC `-tool` frames).
// This is strictly a wrapper pass/fail check, NEVER a TLC verdict classifier: on failure it returns only
// `quint_verify_timeout`, `tlc_oom`, `tlc_non_empty_queue`, or `quint_verify_failed`, and the final safety
// or must-fail TLC verdict always comes exclusively from `classifyTlcResult` over framed direct TLC.
export function checkQuintVerifyWrapperStatus(result: TlcProcessInput): { ok: boolean; reason: string; detail: string } {
  const output = `${result.stdout}\n${result.stderr}`;
  if (result.timedOut) {
    return { ok: false, reason: "quint_verify_timeout", detail: firstLine(output) || "quint verify timed out" };
  }
  if (JVM_OOM_LINE_PATTERN.test(result.stderr) || JVM_OOM_LINE_PATTERN.test(result.stdout)) {
    return { ok: false, reason: "tlc_oom", detail: firstLine(result.stderr || result.stdout) || "quint verify OOM" };
  }
  if (result.code !== 0) {
    return { ok: false, reason: "quint_verify_failed", detail: firstLine(result.stderr || result.stdout) || `quint verify exited ${String(result.code)}` };
  }
  const countMatches = [...output.matchAll(/^(\d+(?:,\d{3})*) states generated,\s*(\d+(?:,\d{3})*) distinct states found,\s*(\d+(?:,\d{3})*) states left on queue\.$/gm)];
  const lastCount = countMatches[countMatches.length - 1];
  const depthMatch = /The depth of the complete state graph search is (\d+)\./.exec(output);
  const cleanMarker =
    /Model checking completed\.\s*No error has been found\./.test(output) &&
    /\[ok\]\s*No violation found/.test(output);
  if (!cleanMarker || !lastCount || !depthMatch) {
    return { ok: false, reason: "quint_verify_failed", detail: firstLine(output) || "quint verify exited 0 without completion proof" };
  }
  const anyNonEmptyQueue = countMatches.some((match) => parseStrictCount(match[3] ?? "") !== 0);
  if (anyNonEmptyQueue) {
    return { ok: false, reason: "tlc_non_empty_queue", detail: "quint verify exited 0 with non-empty state queue" };
  }
  return { ok: true, reason: "", detail: "" };
}

export function mapDirectTlcVerdict(
  verdict: TlcVerdict,
  specRel: string,
  tlcWallMs: number,
): {
  ok: boolean;
  reason: string;
  detail: string;
  messageCode: number | null;
  violatedInvariant: string;
  statesGenerated: number;
  distinctStates: number;
  depth: number;
  counterexampleDepth: number;
  tlcDurationMs: number;
  tlcWallMs: number;
} {
  const base = {
    ok: false,
    reason: verdict.reason,
    detail: verdict.detail,
    messageCode: verdict.messageCode,
    violatedInvariant: verdict.violatedInvariant,
    statesGenerated: verdict.statesGenerated,
    distinctStates: verdict.distinctStates,
    depth: verdict.depth,
    counterexampleDepth: verdict.counterexampleDepth,
    tlcDurationMs: verdict.tlcDurationMs,
    tlcWallMs,
  };
  if (verdict.kind === "ok") return { ...base, ok: true, reason: "", detail: "" };
  const clockFailure = mapClockPropertyFailure(verdict, specRel, { allowInit: true, allowEdge: true });
  if (clockFailure) return { ...base, reason: clockFailure.reason, detail: clockFailure.detail };
  return base;
}
