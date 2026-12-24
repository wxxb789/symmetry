import * as v from "valibot";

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

export interface DirectTlcResult {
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
  verdict?: TlcVerdict;
}

type ProcessStatus = { code: number | null; stdout: string; stderr: string; timedOut?: boolean };

export interface TlcProcessInput extends ProcessStatus {
  durationMs?: number;
  statsJson?: unknown;
  traceJson?: unknown;
}

export interface TlcExpectedViolation {
  kind: "invariant_violation" | "property_violation";
  name: string;
  messageCode: number;
}

const count = v.pipe(v.number(), v.safeInteger(), v.minValue(0));
const statsSchema = v.strictObject({
  queue: count, distinct: count, initial: count, generated: count, diameter: count, duration: count, worker: count,
});
const stateObject = v.pipe(v.record(v.string(), v.unknown()), v.check((state) => Object.keys(state).length > 0));
const stateEntry = v.strictTuple([count, stateObject]);
const traceSchema = v.strictObject({
  counterexample: v.strictObject({
    state: v.pipe(v.array(stateEntry), v.nonEmpty(), v.check((states) => states.every(([level], index) => level === index + 1))),
    action: v.array(v.strictTuple([stateEntry, stateObject, stateEntry])),
  }),
  vars: v.pipe(v.array(v.pipe(v.string(), v.nonEmpty())), v.nonEmpty()),
});
const verifySchema = v.object({
  stage: v.literal("verifying"), status: v.literal("ok"), errors: v.strictTuple([]), invariants: v.array(v.string()),
});

export const EC_TLC_INVARIANT_VIOLATED_INITIAL = 2107;
export const EC_TLC_PROPERTY_VIOLATED_INITIAL = 2108;
export const EC_TLC_INVARIANT_VIOLATED_BEHAVIOR = 2110;
export const EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR = 2112;
export const EC_TLC_TEMPORAL_PROPERTY_VIOLATED = 2116;

// Apalache 0.62.4 / tlc2.output.EC$ExitStatus, plus HotSpot ExitOnOutOfMemoryError.
const knownExits = new Set([0, 3, 11, 12, 13, 75, 76, 77, 150, 151, 152, 153, 255]);
const oomCodes = new Set([1001, 1002, 1003]);
const syntaxExits = new Set([150, 151]);
const syntaxCodes = new Set([3002, 2229, 5001, 5002, 5003, 5004, 5005, 5006, 5007]);
const runtimeExits = new Set([75, 76, 77, 152, 153, 255]);
const runtimeCodes = new Set([1000, 1005, 2111, 2113, 2179]);
const infoCodes = new Set([
  2185, 2186, 2187, 2189, 2190, 2191, 2192, 2193, 2194, 2195, 2196, 2199, 2200, 2207, 2208, 2211, 2212,
  2219, 2220, 2262, 2267, 2268, 2269,
]);
const preludeOrder = new Map([
  [2262, 0], [2187, 1], [2220, 2], [2219, 3], [2185, 4], [2255, 5], [2212, 5],
  [2189, 6], [2269, 7], [2190, 8], [2191, 8], [2207, 8], [2208, 8],
]);
const trailerCodes = new Set([2199, 2194, 2268, 2186]);
const traceKinds = new Map([[2121, 1], [2264, 1], [2217, 4], [2218, 4], [2122, 4]]);
const behaviorFrames = [2121, 2217, 2218, 2122];
const violationRules = new Map<number, {
  exit: 11 | 12 | 13; prefix: string; suffix: string; depth: number; atInit: boolean; traceFrames: readonly number[];
}>([
  [2114, { exit: 11, prefix: "", suffix: "Deadlock reached.", depth: 1, atInit: false, traceFrames: behaviorFrames }],
  [2107, { exit: 12, prefix: "Invariant ", suffix: " is violated by the initial state:", depth: 1, atInit: true, traceFrames: [] }],
  [2110, { exit: 12, prefix: "Invariant ", suffix: " is violated.", depth: 2, atInit: false, traceFrames: behaviorFrames }],
  [2108, { exit: 13, prefix: "Property ", suffix: " is violated by the initial state:", depth: 1, atInit: true, traceFrames: [] }],
  [2112, { exit: 13, prefix: "Action property ", suffix: " is violated.", depth: 2, atInit: false, traceFrames: behaviorFrames }],
  [2116, { exit: 13, prefix: "Temporal property ", suffix: " was violated.", depth: 1, atInit: false, traceFrames: [...behaviorFrames, 2264] }],
]);

type Frame = { code: number; kind: number; body: string[]; parent: Frame | undefined };
const marker = "@!@!@";
const startMarker = `${marker}STARTMSG `;
const endMarker = `${marker}ENDMSG `;
const tailMarker = ` ${marker}`;

function decimalInteger(text: string): number | null {
  const value = Number(text);
  return Number.isSafeInteger(value) && value >= 0 && String(value) === text ? value : null;
}

// Keep only closed frames. Malformed output cannot prove a verdict, but a later closed 2193 still contradicts a failing exit.
function parseTlcToolStream(stdout: string): { frames: Frame[]; malformedDetail: string | null } {
  const frames: Frame[] = [];
  const stack: Frame[] = [];
  let malformedDetail: string | null = null;
  for (const raw of stdout.split("\n")) {
    const line = raw.endsWith("\r") ? raw.slice(0, -1) : raw;
    if (line.startsWith(startMarker) && line.endsWith(tailMarker)) {
      const payload = line.slice(startMarker.length, -tailMarker.length);
      const colon = payload.indexOf(":");
      const code = colon > 0 ? decimalInteger(payload.slice(0, colon)) : null;
      const kind = colon > 0 ? decimalInteger(payload.slice(colon + 1)) : null;
      if (code !== null && kind !== null && kind <= 4) {
        stack.push({ code, kind, body: [], parent: stack.at(-1) });
      } else {
        malformedDetail ??= `invalid STARTMSG ${payload}`;
      }
    } else if (line.startsWith(endMarker) && line.endsWith(tailMarker)) {
      const code = decimalInteger(line.slice(endMarker.length, -tailMarker.length));
      const frame = stack.pop();
      if (!frame || code !== frame.code) {
        malformedDetail ??= `stray or mismatched ENDMSG: ${line}`;
        stack.length = 0;
      } else {
        frames.push(frame);
      }
    } else if (line.includes(marker)) {
      malformedDetail ??= "malformed TLC framing marker";
    } else {
      const frame = stack.at(-1);
      if (frame) frame.body.push(line);
      else if (line) malformedDetail ??= `unframed stdout: ${line}`;
    }
  }
  if (stack.length) malformedDetail ??= `unterminated STARTMSG ${String(stack.at(-1)?.code)}`;
  return { frames, malformedDetail };
}

function probabilityLine(line: string | undefined, prefix: string): boolean {
  if (!line?.startsWith(prefix)) return false;
  const text = line.slice(prefix.length);
  const value = Number(text);
  if (!text || !Number.isFinite(value) || value < 0 || value > 1) return false;
  const [mantissa = "", exponent, ...extra] = text.split("E");
  const [whole = "", fraction, ...extraDots] = mantissa.split(".");
  const digits = (part: string): boolean => part.length > 0 && Array.from(part).every((char) => char >= "0" && char <= "9");
  return extra.length === 0 && extraDots.length === 0 &&
    (fraction === undefined ? digits(whole) : (whole === "" || digits(whole)) && digits(fraction)) &&
    (whole.length <= 1 || !whole.startsWith("0")) &&
    (exponent === undefined || digits(exponent.startsWith("-") ? exponent.slice(1) : exponent));
}

function isCompletion({ kind, body }: Frame): boolean {
  if (kind !== 0 || body[0] !== "Model checking completed. No error has been found.") return false;
  return body.length === 1 ||
    ((body.length === 4 || body.length === 5) &&
      body[1] === "  Estimates of the probability that TLC did not check all reachable states" &&
      body[2] === "  because two distinct states had the same fingerprint:" &&
      probabilityLine(body[3], "  calculated (optimistic):  val = ") &&
      (body.length === 4 || probabilityLine(body[4], "  based on the actual fingerprints:  val = ")));
}

function violationSymbol(frame: Frame, rule: { prefix: string; suffix: string; atInit: boolean }): string | null {
  const line = frame.body[0] ?? "";
  if (!line.startsWith(rule.prefix) || !line.endsWith(rule.suffix) ||
    (!rule.atInit && frame.body.slice(1).some((part) => part.length > 0))) return null;
  const symbol = line.slice(rule.prefix.length, -rule.suffix.length);
  const letter = (char: string): boolean => (char >= "A" && char <= "Z") || (char >= "a" && char <= "z") || char === "_";
  return Array.from(symbol).every((char, index) => letter(char) || (index > 0 && char >= "0" && char <= "9")) ? symbol : null;
}

function isOrdinary({ code, kind, parent }: Frame): boolean {
  return !parent && ((kind === 0 && infoCodes.has(code)) || (kind === 3 && (code === 2255 || code === 2401)));
}

function isError({ code, kind }: Frame): boolean {
  return kind === 1 || kind === 2 || violationRules.has(code) || oomCodes.has(code) || syntaxCodes.has(code) || runtimeCodes.has(code);
}

function unorderedFrames(frames: readonly Frame[], primary: Frame): boolean {
  // TLC emits one terminal result before terminal statistics and finishes last. Progress can interleave.
  let sawPrimary = false;
  let preludePhase = -1;
  let tracePhase = 0;
  let trailerPhase = -1;
  const headers = new Set<number>();
  for (const frame of frames) {
    const prelude = preludeOrder.get(frame.code);
    if (frame === primary) {
      sawPrimary = true;
    } else if (prelude !== undefined) {
      if (sawPrimary || prelude < preludePhase) return true;
      preludePhase = prelude;
    } else if (trailerCodes.has(frame.code)) {
      const next = frame.code === 2199 ? 0 : frame.code === 2194 ? 1 : frame.code === 2268 ? 2 : 3;
      if (!sawPrimary || next <= trailerPhase) return true;
      trailerPhase = next;
    } else if (traceKinds.has(frame.code)) {
      if (!sawPrimary || trailerPhase >= 0) return true;
      if (frame.code === 2121 || frame.code === 2264) {
        if (tracePhase > 1 || headers.has(frame.code)) return true;
        headers.add(frame.code);
        tracePhase = 1;
      } else if (frame.code === 2217) {
        if (tracePhase > 2) return true;
        tracePhase = 2;
      } else {
        if (tracePhase !== 2) return true;
        tracePhase = 3;
      }
    } else if (trailerPhase === 3) {
      return true;
    }
  }
  return false;
}

function firstLine(text: string): string {
  return text.trimStart().split("\n", 1)[0]?.trimEnd() ?? "";
}

export function formatTlcDuration(tlcDurationMs: number): string {
  if (tlcDurationMs <= 0) return "0s";
  if (tlcDurationMs < 1000) return `${String(tlcDurationMs)}ms`;
  return `${String(Number((tlcDurationMs / 1000).toFixed(3)))}s`;
}

export function classifyTlcResult(result: TlcProcessInput): TlcVerdict {
  const parsedStats = v.safeParse(statsSchema, result.statsJson);
  const stats = parsedStats.success ? parsedStats.output : undefined;
  const base: TlcVerdict = {
    kind: "tlc_output_unparsed", reason: "tlc_output_unparsed", detail: "", messageCode: null,
    violatedInvariant: "", violatedProperty: "", violatedAtInit: false,
    statesGenerated: stats?.generated ?? 0, distinctStates: stats?.distinct ?? 0,
    statesLeftOnQueue: stats?.queue ?? null, depth: stats?.diameter ?? 0,
    counterexampleDepth: 0, tlcDurationMs: (stats?.duration ?? 0) * 1000, framed: false,
  };
  const verdict = (kind: TlcVerdictKind, detail: string, messageCode: number | null = null): TlcVerdict => ({
    ...base, kind, messageCode, detail,
    reason: kind === "ok" ? "" : kind === "invariant_violation" || kind === "property_violation" ||
      kind === "deadlock" || kind === "tlc_output_unparsed" ? kind : `tlc_${kind}`,
  });
  const unparsed = (detail: string, code?: number): TlcVerdict => verdict("tlc_output_unparsed", detail, code);
  const frameFailure = (kind: TlcVerdictKind, frame: Frame): TlcVerdict =>
    verdict(kind, `EC ${String(frame.code)}:${String(frame.kind)}: ${frame.body[0] ?? ""}`, frame.code);
  if (result.timedOut) return verdict("timeout", firstLine(result.stderr || result.stdout) || "TLC timed out");

  const { code } = result;
  const { frames, malformedDetail } = parseTlcToolStream(result.stdout);
  base.framed = frames.length > 0 && malformedDetail === null;
  const success = frames.find((frame) => frame.code === 2193);
  if (code !== 0 && success) return verdict("bad_exit", `TLC reported completion with exit ${String(code)}`, 2193);
  if (code === 3) return verdict("oom", firstLine(result.stderr || result.stdout) || "JVM exited on out of memory");
  if (code === null || !knownExits.has(code)) return verdict("unknown_exit", `undocumented TLC exit ${String(code)}`);
  if (result.stderr.trim()) return unparsed(`unexpected stderr: ${firstLine(result.stderr)}`);
  if (malformedDetail) return unparsed(malformedDetail);

  if (code === 0) {
    let unexpected: Frame | undefined;
    for (const frame of frames) {
      if (isOrdinary(frame)) continue;
      if (isError(frame)) return frameFailure("mixed_error", frame);
      unexpected ??= frame;
    }
    if (unexpected) return frameFailure("tlc_output_unparsed", unexpected);
    if (!success || !isCompletion(success) || frames.some((frame) => frame !== success && frame.code === 2193) ||
      unorderedFrames(frames, success)) return unparsed("missing, malformed, or out-of-order TLC completion frame");
    if (result.traceJson !== undefined) return unparsed("unexpected counterexample JSON on exit 0");
    if (!stats) return unparsed("missing or invalid TLC statistics JSON");
    if (stats.queue !== 0) return verdict("non_empty_queue", `TLC exited 0 with ${String(stats.queue)} states on queue`, 2199);
    return verdict("ok", "", 2193);
  }

  const primary = frames.find((frame) => violationRules.has(frame.code));
  const rule = primary && violationRules.get(primary.code);
  if (primary && rule) {
    if (primary.kind !== 1 || primary.parent) return frameFailure("mixed_error", primary);
    let unexpected: Frame | undefined;
    for (const frame of frames) {
      if (frame === primary || isOrdinary(frame)) continue;
      const kind = traceKinds.get(frame.code);
      if (kind !== undefined && !frame.parent && kind === frame.kind && rule.traceFrames.includes(frame.code)) continue;
      if (kind !== undefined || isError(frame)) return frameFailure("mixed_error", frame);
      unexpected ??= frame;
    }
    if (unexpected) return frameFailure("tlc_output_unparsed", unexpected);
    if (code !== rule.exit) return verdict("bad_exit", `violation frame paired with mismatched exit ${String(code)}`, primary.code);
    if (unorderedFrames(frames, primary)) return unparsed("out-of-order TLC violation frames", primary.code);
    const symbol = violationSymbol(primary, rule);
    if (symbol === null || (code !== 11 && !symbol)) return unparsed("malformed TLC violation body", primary.code);
    if (code === 11 && !stats) return unparsed("missing or invalid TLC statistics JSON", primary.code);
    const trace = v.safeParse(traceSchema, result.traceJson);
    if (!trace.success || trace.output.counterexample.state.length < rule.depth ||
      (rule.depth === 2 && trace.output.counterexample.action.length === 0)) {
      return unparsed("missing or invalid TLC counterexample JSON", primary.code);
    }
    base.counterexampleDepth = trace.output.counterexample.state.length;
    if (code === 11) return verdict("deadlock", "TLC reported a deadlock with deadlock checking enabled", primary.code);
    base.violatedAtInit = rule.atInit;
    if (code === 12) base.violatedInvariant = symbol;
    else base.violatedProperty = symbol;
    return verdict(code === 12 ? "invariant_violation" : "property_violation",
      `${code === 12 ? "violated" : "property"}=${symbol}${rule.atInit ? " (initial state)" : ""}`, primary.code);
  }

  const errors = frames.filter((frame) => !isOrdinary(frame));
  const oom = errors.find((frame) => !frame.parent && frame.kind === 1 && oomCodes.has(frame.code));
  if (oom) {
    if (errors.length !== 1) return verdict("mixed_error", "OOM mixed with other TLC frames", oom.code);
    if (unorderedFrames(frames, oom)) return unparsed("out-of-order TLC OOM frame", oom.code);
    return frameFailure("oom", oom);
  }
  const syntax = errors.find((frame) => frame.kind === 1 && syntaxCodes.has(frame.code));
  const runtime = errors.find((frame) => !frame.parent && frame.kind === 1 && runtimeCodes.has(frame.code));
  const evaluation = runtime?.code === 2111 || runtime?.code === 2113 ? runtime : undefined;
  const error = errors.find((frame) => {
    if (evaluation) {
      if (frame.code === 2179 && frame.parent) {
        return frame.parent !== evaluation || (frame.kind !== 0 && frame.kind !== 1);
      }
      if (!frame.parent && traceKinds.get(frame.code) === frame.kind && behaviorFrames.includes(frame.code)) return false;
    }
    return frame.kind !== 1 || (!syntaxCodes.has(frame.code) && !runtimeCodes.has(frame.code));
  });
  if (error) return frameFailure("tlc_output_unparsed", error);
  if (evaluation && unorderedFrames(frames, evaluation)) return unparsed("out-of-order TLC evaluation frames", evaluation.code);
  if (syntaxExits.has(code) || syntax) return syntax ? frameFailure("syntax_error", syntax) : verdict("syntax_error", `TLC syntax/config error (exit ${String(code)})`);
  if (runtimeExits.has(code) || runtime) return runtime ? frameFailure("runtime_error", runtime) : verdict("runtime_error", `TLC runtime error (exit ${String(code)})`);
  return unparsed(`TLC exit ${String(code)} without a matching framed verdict`);
}

export function matchesExpectedTlcViolation(verdict: TlcVerdict, expected: TlcExpectedViolation): boolean {
  return verdict.kind === expected.kind && verdict.messageCode === expected.messageCode && expected.name.length > 0 &&
    (expected.kind === "invariant_violation" ? verdict.violatedInvariant : verdict.violatedProperty) === expected.name;
}

export function checkQuintVerifyWrapperStatus(result: ProcessStatus, verifyJson: unknown): { ok: boolean; reason: string; detail: string } {
  if (result.timedOut) return { ok: false, reason: "quint_verify_timeout", detail: "quint verify timed out" };
  if (result.code !== 0 || !v.is(verifySchema, verifyJson)) {
    return { ok: false, reason: "quint_verify_failed", detail: firstLine(result.stderr || result.stdout) ||
      `quint verify exited ${String(result.code)} without valid verification JSON` };
  }
  return { ok: true, reason: "", detail: "" };
}

export function mapDirectTlcVerdict(verdict: TlcVerdict, specRel: string, tlcWallMs: number): DirectTlcResult & { verdict: TlcVerdict } {
  const base = {
    ok: verdict.kind === "ok", reason: verdict.reason, detail: verdict.detail, messageCode: verdict.messageCode,
    violatedInvariant: verdict.violatedInvariant, statesGenerated: verdict.statesGenerated, distinctStates: verdict.distinctStates,
    depth: verdict.depth, counterexampleDepth: verdict.counterexampleDepth, tlcDurationMs: verdict.tlcDurationMs, tlcWallMs, verdict,
  };
  if (matchesExpectedTlcViolation(verdict, { kind: "property_violation", name: "ClockStartsAtZero", messageCode: EC_TLC_PROPERTY_VIOLATED_INITIAL })) {
    return { ...base, reason: "clock_init_nonzero", detail: `${specRel}: initial state violated ClockStartsAtZero (${verdict.detail})` };
  }
  if (matchesExpectedTlcViolation(verdict, { kind: "property_violation", name: "ClockEdgeProperty", messageCode: EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR })) {
    return { ...base, reason: "clock_schedule_mismatch", detail: `${specRel}: production step violated ClockEdgeProperty (${verdict.detail})` };
  }
  return base;
}
