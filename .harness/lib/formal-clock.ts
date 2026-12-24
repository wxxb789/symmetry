import {
  EC_TLC_ACTION_PROPERTY_VIOLATED_BEHAVIOR,
  EC_TLC_INVARIANT_VIOLATED_BEHAVIOR,
  EC_TLC_INVARIANT_VIOLATED_INITIAL,
  EC_TLC_PROPERTY_VIOLATED_INITIAL,
  matchesExpectedTlcViolation,
  type TlcVerdict,
} from "./formal-tlc.ts";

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

export function mapClockPropertyFailure(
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
