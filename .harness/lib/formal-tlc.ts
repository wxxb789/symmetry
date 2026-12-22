export type TlcVerdictKind =
  | "ok"
  | "invariant_violation"
  | "property_violation"
  | "deadlock"
  | "oom"
  | "tlc_error"
  | "tlc_output_unparsed";

export interface TlcVerdict {
  kind: TlcVerdictKind;
  detail: string;
  violatedInvariant: string;
  violatedProperty: string;
  violatedAtInit: boolean;
  statesGenerated: number;
  distinctStates: number;
  depth: number;
  counterexampleDepth: number;
  tlcSeconds: number;
}

interface TlcToolMessage {
  code: number;
  kind: number;
  body: string;
}

const TLC_OOM_PATTERN =
  /OutOfMemoryError|Java heap space|GC overhead limit exceeded|Could not reserve enough space|unable to create native thread/i;

function firstLine(value: string): string {
  const line = value.split(/\r?\n/).find((entry) => entry.trim().length > 0) ?? "";
  return line.trim();
}

function parseCount(value: string): number {
  return Number(value.replaceAll(",", ""));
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
    `ClockEdgeProperty == [][clock' = clock \\/ ${edgeDisj}]_clock`,
  ];
  if (includeReachability) {
    lines.push(`ClockEdgeStep == q_step /\\ (${edgeDisj})`);
    lines.push(`ClockScheduleNotReached == clock /= ${String(maxTick)}`);
  }
  return lines.join("\n");
}

export function mapClockReachVerdict(
  verdict: TlcVerdict,
  specRel: string,
  declaredTicks: readonly number[],
): { ok: boolean; reason: string; detail: string } {
  const expectedDepth = declaredTicks.length + 1;
  if (verdict.kind === "property_violation" && verdict.violatedProperty === "ClockStartsAtZero") {
    return { ok: false, reason: "clock_schedule_mismatch", detail: `${specRel}: initial state does not start at clock = 0 (${verdict.detail})` };
  }
  if (verdict.kind === "invariant_violation" && verdict.violatedInvariant === "ClockScheduleNotReached") {
    if (verdict.violatedAtInit || verdict.counterexampleDepth < expectedDepth) {
      return {
        ok: false,
        reason: "clock_schedule_mismatch",
        detail: `${specRel}: reached MaxClock without traversing 0->${declaredTicks.join("->")} (depth=${String(verdict.counterexampleDepth)} initViolation=${String(verdict.violatedAtInit)})`,
      };
    }
    return { ok: true, reason: "", detail: "" };
  }
  if (verdict.kind === "ok") {
    return { ok: false, reason: "clock_schedule_mismatch", detail: `${specRel}: production step did not traverse 0->${declaredTicks.join("->")}` };
  }
  if (verdict.kind === "oom") return { ok: false, reason: "tlc_oom", detail: `${specRel}: ${verdict.detail}` };
  if (verdict.kind === "deadlock") return { ok: false, reason: "deadlock", detail: `${specRel}: ${verdict.detail}` };
  return {
    ok: false,
    reason: verdict.kind === "tlc_output_unparsed" ? "tlc_output_unparsed" : "tlc_error",
    detail: `${specRel}: clock reachability failed (${verdict.detail})`,
  };
}

export function mapClockEdgePropertyVerdict(
  verdict: TlcVerdict,
  specRel: string,
): { ok: boolean; reason: string; detail: string } {
  if (
    verdict.kind === "property_violation" &&
    (verdict.violatedProperty === "ClockEdgeProperty" || verdict.violatedProperty === "ClockStartsAtZero")
  ) {
    return {
      ok: false,
      reason: "clock_schedule_mismatch",
      detail: `${specRel}: production step violated ${verdict.violatedProperty} (${verdict.detail})`,
    };
  }
  if (verdict.kind === "deadlock") return { ok: false, reason: "deadlock", detail: `${specRel}: ${verdict.detail}` };
  if (verdict.kind === "oom") return { ok: false, reason: "tlc_oom", detail: `${specRel}: ${verdict.detail}` };
  if (verdict.kind !== "ok") {
    return {
      ok: false,
      reason: verdict.kind === "tlc_output_unparsed" ? "tlc_output_unparsed" : "tlc_error",
      detail: `${specRel}: clock edge verification failed (${verdict.detail})`,
    };
  }
  return { ok: true, reason: "", detail: "" };
}

export function classifyQuintVerifyResult(result: { code: number | null; stdout: string; stderr: string }): TlcVerdict {
  const output = `${result.stdout}\n${result.stderr}`;
  const counts = /([\d,]+) states generated,\s*([\d,]+) distinct states found/.exec(output);
  const depthMatch = /The depth of the complete state graph search is (\d+)\./.exec(output);
  const base: TlcVerdict = {
    kind: "tlc_error",
    detail: "",
    violatedInvariant: "",
    violatedProperty: "",
    violatedAtInit: false,
    statesGenerated: counts ? parseCount(counts[1] ?? "0") : 0,
    distinctStates: counts ? parseCount(counts[2] ?? "0") : 0,
    depth: depthMatch ? Number(depthMatch[1] ?? "0") : 0,
    counterexampleDepth: parseCounterexampleDepth(output),
    tlcSeconds: parseTlcSeconds(output),
  };
  if (result.code === 0) {
    if (!/No error has been found|No violation found/.test(output) || !counts || !depthMatch) {
      return { ...base, kind: "tlc_output_unparsed", detail: firstLine(output) || "quint verify exited 0 without completion proof" };
    }
    return { ...base, kind: "ok" };
  }
  if (TLC_OOM_PATTERN.test(output)) {
    return { ...base, kind: "oom", detail: firstLine(result.stderr || result.stdout) || `quint verify OOM (exit ${String(result.code)})` };
  }
  const violation = /Invariant (\S+) is violated\.?/.exec(output);
  if (violation) {
    return { ...base, kind: "invariant_violation", violatedInvariant: violation[1] ?? "", detail: `quint verify violated=${violation[1] ?? "unknown"}` };
  }
  if (/Deadlock reached/i.test(output)) {
    return { ...base, kind: "deadlock", detail: "quint verify reported a deadlock" };
  }
  return { ...base, kind: "tlc_error", detail: firstLine(output) || `quint verify exited ${String(result.code)}` };
}

export function parseTlcSeconds(output: string): number {
  const match = /Finished in (?:(\d+)h )?(?:(\d+)min )?(\d+)s/.exec(output);
  if (!match) return 0;
  const hours = Number(match[1] ?? "0");
  const minutes = Number(match[2] ?? "0");
  const seconds = Number(match[3] ?? "0");
  return hours * 3600 + minutes * 60 + seconds;
}

export function parseCounterexampleDepth(output: string): number {
  const numbers = [...output.matchAll(/^State (\d+):/gm)].map((match) => Number(match[1] ?? "0"));
  const toolStates = [...output.matchAll(/@!@!@STARTMSG 2217:4 @!@!@\r?\n(\d+):/g)].map((match) => Number(match[1] ?? "0"));
  const combined = [...numbers, ...toolStates];
  return combined.length > 0 ? Math.max(...combined) : 0;
}

function parseTlcToolMessages(output: string): TlcToolMessage[] {
  const messages: TlcToolMessage[] = [];
  const pattern = /@!@!@STARTMSG (\d+):(\d+) @!@!@\r?\n?([\s\S]*?)@!@!@ENDMSG \1 @!@!@/g;
  for (const match of output.matchAll(pattern)) {
    messages.push({
      code: Number(match[1] ?? "0"),
      kind: Number(match[2] ?? "0"),
      body: (match[3] ?? "").trim(),
    });
  }
  return messages;
}

// Fail-closed classifier over pinned TLC2 `-tool` message frames and exit codes:
//   exit 0  + EC 2193 ("Model checking completed. No error has been found.") + EC 2199 + EC 2194 + no kind=1 errors => "ok"
//   exit 11 + EC 2114 ("Deadlock reached.") => "deadlock"
//   exit 12 + EC 2107 / EC 2110 ("Invariant <X> is violated...") => "invariant_violation"
//   exit 13 + EC 2108 / EC 2112 ("Property / Action property <X> is violated...") => "property_violation"
//   non-zero + JVM OOM signature => "oom"
//   exit 0 without positive completion proof => "tlc_output_unparsed"
//   anything else (syntax/SANY 150/3002, runtime 75/1000, mismatched exit+text, unknown) => "tlc_error"
export function classifyTlcResult(result: { code: number | null; stdout: string; stderr: string }): TlcVerdict {
  const output = `${result.stdout}\n${result.stderr}`;
  const messages = parseTlcToolMessages(output);
  const hasToolFraming = messages.length > 0;
  const byCode = (code: number): TlcToolMessage | undefined => messages.find((entry) => entry.code === code);
  const tlcSeconds = parseTlcSeconds(output);
  const counterexampleDepth = parseCounterexampleDepth(output);
  const countsText = byCode(2199)?.body ?? output;
  const counts = /([\d,]+) states generated,\s*([\d,]+) distinct states found/.exec(countsText);
  const depthText = byCode(2194)?.body ?? output;
  const depthMatch = /The depth of the complete state graph search is (\d+)\./.exec(depthText);
  const statesGenerated = counts ? parseCount(counts[1] ?? "0") : 0;
  const distinctStates = counts ? parseCount(counts[2] ?? "0") : 0;
  const depth = depthMatch ? Number(depthMatch[1] ?? "0") : 0;
  const base: TlcVerdict = {
    kind: "tlc_error",
    detail: "",
    violatedInvariant: "",
    violatedProperty: "",
    violatedAtInit: false,
    statesGenerated,
    distinctStates,
    depth,
    counterexampleDepth,
    tlcSeconds,
  };

  if (result.code === 0) {
    const errorMsg = messages.find((entry) => entry.kind === 1);
    if (errorMsg) {
      return { ...base, kind: "tlc_error", detail: firstLine(errorMsg.body) || `TLC error message ${String(errorMsg.code)}` };
    }
    const okSignal = hasToolFraming
      ? Boolean(byCode(2193)) && /Model checking completed\.\s*No error has been found\./.test(byCode(2193)?.body ?? "")
      : /No error has been found/.test(output);
    if (!okSignal || !counts || !depthMatch) {
      return { ...base, kind: "tlc_output_unparsed", detail: firstLine(output) || "TLC exited 0 without completion proof" };
    }
    return { ...base, kind: "ok" };
  }

  if (TLC_OOM_PATTERN.test(output)) {
    return { ...base, kind: "oom", detail: firstLine(result.stderr || result.stdout) || `TLC OOM (exit ${String(result.code)})` };
  }

  const initInvMsg = byCode(2107);
  const invMsg = byCode(2110);
  if (result.code === 12 && (initInvMsg || invMsg || !hasToolFraming)) {
    const initMatch = /Invariant (\S+) is violated by the initial state/.exec(initInvMsg?.body ?? output);
    if (initMatch) {
      const name = initMatch[1] ?? "";
      return {
        ...base,
        kind: "invariant_violation",
        violatedInvariant: name,
        violatedAtInit: true,
        detail: `violated=${name} (initial state)`,
      };
    }
    const stepMatch = /Invariant (\S+) is violated\.?/.exec(invMsg?.body ?? output);
    if (stepMatch) {
      const name = stepMatch[1] ?? "";
      return {
        ...base,
        kind: "invariant_violation",
        violatedInvariant: name,
        detail: `violated=${name}`,
      };
    }
  }

  const initPropMsg = byCode(2108);
  const actionPropMsg = byCode(2112);
  if (result.code === 13 && (initPropMsg || actionPropMsg || !hasToolFraming)) {
    const initPropMatch = /Property (\S+) is violated by the initial state/.exec(initPropMsg?.body ?? output);
    if (initPropMatch) {
      const name = initPropMatch[1] ?? "";
      return {
        ...base,
        kind: "property_violation",
        violatedProperty: name,
        violatedAtInit: true,
        detail: `property=${name} violated by initial state`,
      };
    }
    const actionPropMatch = /Action property (\S+) is violated\.?/.exec(actionPropMsg?.body ?? output);
    if (actionPropMatch) {
      const name = actionPropMatch[1] ?? "";
      return {
        ...base,
        kind: "property_violation",
        violatedProperty: name,
        detail: `property=${name} violated`,
      };
    }
  }

  const deadlockMsg = byCode(2114);
  if (result.code === 11 && (deadlockMsg || (!hasToolFraming && /Deadlock reached/i.test(output)))) {
    return {
      ...base,
      kind: "deadlock",
      detail: "TLC reported a deadlock with deadlock checking enabled",
    };
  }

  const errorMsg = messages.find((entry) => entry.kind === 1);
  return {
    ...base,
    kind: "tlc_error",
    detail: firstLine(errorMsg?.body || result.stderr || result.stdout) || `TLC exited ${String(result.code)}`,
  };
}

export function mapDirectTlcVerdict(
  verdict: TlcVerdict,
  specRel: string,
  tlcWallMs: number,
): {
  ok: boolean;
  reason: string;
  detail: string;
  violatedInvariant: string;
  statesGenerated: number;
  distinctStates: number;
  depth: number;
  counterexampleDepth: number;
  tlcSeconds: number;
  tlcWallMs: number;
} {
  const base = {
    ok: false,
    reason: "",
    detail: "",
    violatedInvariant: "",
    statesGenerated: 0,
    distinctStates: 0,
    depth: 0,
    counterexampleDepth: verdict.counterexampleDepth,
    tlcSeconds: verdict.tlcSeconds,
    tlcWallMs,
  };
  if (verdict.kind === "invariant_violation") {
    return { ...base, reason: "invariant_violation", violatedInvariant: verdict.violatedInvariant, detail: verdict.detail };
  }
  if (
    verdict.kind === "property_violation" &&
    (verdict.violatedProperty === "ClockEdgeProperty" || verdict.violatedProperty === "ClockStartsAtZero")
  ) {
    return {
      ...base,
      reason: "clock_schedule_mismatch",
      detail: `${specRel}: production step violated ${verdict.violatedProperty} (${verdict.detail})`,
    };
  }
  if (verdict.kind === "deadlock") return { ...base, reason: "deadlock", detail: verdict.detail };
  if (verdict.kind === "oom") return { ...base, reason: "tlc_oom", detail: verdict.detail };
  if (verdict.kind !== "ok") {
    return {
      ...base,
      reason: verdict.kind === "tlc_output_unparsed" ? "tlc_output_unparsed" : "tlc_error",
      detail: verdict.detail,
    };
  }
  return {
    ...base,
    ok: true,
    statesGenerated: verdict.statesGenerated,
    distinctStates: verdict.distinctStates,
    depth: verdict.depth,
  };
}
