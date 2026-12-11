import { randomUUID } from "node:crypto";
import { createInterface } from "node:readline";
import { join } from "node:path";
import { writeFileSync } from "node:fs";
import { APP_FILE_CONTENT, REPLY_MARKER, SYNTHETIC_SECRET } from "./config.ts";

/**
 * Deterministic stand-in for a supervised coding-agent CLI.
 *
 * Speaks exactly the daemon's supervised stdin/stdout protocol: consume the canonical
 * `seed` frame and acknowledge it, request one tool approval and block for the driver's
 * decision, then mutate the worktree, print a reply that carries a synthetic credential,
 * and exit 0. The daemon (never this process) scrubs the credential before egress.
 */

const SEED_TIMEOUT_MS = 60_000;
const APPROVAL_TIMEOUT_MS = 180_000;

async function emitFrame(frame: Record<string, unknown>): Promise<void> {
  await writeAll(`${JSON.stringify(frame)}\n`);
}

async function writeAll(text: string): Promise<void> {
  const { promise, resolve, reject } = Promise.withResolvers<void>();
  process.stdout.write(text, (error) => (error === null ? resolve() : reject(error)));
  return promise;
}

async function nextLine(lines: AsyncIterator<string>, timeoutMs: number, what: string): Promise<string> {
  const { promise, resolve, reject } = Promise.withResolvers<string>();
  const timer = setTimeout(() => reject(new Error(`timed out after ${String(timeoutMs)}ms waiting for ${what}`)), timeoutMs);
  void (async () => {
    try {
      const next = await lines.next();
      if (next.done === true) throw new Error(`stdin closed while waiting for ${what}`);
      resolve(next.value);
    } catch (error) {
      reject(error instanceof Error ? error : new Error(String(error)));
    } finally {
      clearTimeout(timer);
    }
  })();
  return promise;
}

async function nextObject(lines: AsyncIterator<string>, timeoutMs: number, what: string): Promise<Record<string, unknown>> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) throw new Error(`timed out waiting for ${what}`);
    const text = (await nextLine(lines, remaining, what)).trim();
    if (text === "") continue;
    const parsed: unknown = JSON.parse(text);
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) continue;
    return Object.fromEntries(Object.entries(parsed));
  }
}

function frameString(frame: Record<string, unknown>, key: string): string {
  const value = frame[key];
  return typeof value === "string" ? value : "";
}

async function main(): Promise<void> {
  const reader = createInterface({ input: process.stdin, crlfDelay: Infinity });
  const lines = reader[Symbol.asyncIterator]();

  const seed = await nextObject(lines, SEED_TIMEOUT_MS, "the canonical seed frame");
  if (frameString(seed, "symmetry_control") !== "seed") {
    throw new Error(`expected a symmetry_control seed frame, got ${JSON.stringify(seed)}`);
  }
  const runId = frameString(seed, "run_id");
  const turnId = frameString(seed, "turn_id");
  const seedSha256 = frameString(seed, "seed_sha256");
  const seedRoomSeq = seed["seed_room_seq"];
  if (runId === "" || turnId === "" || seedSha256 === "") {
    throw new Error("seed frame is missing run_id, turn_id, or seed_sha256");
  }

  await emitFrame({
    symmetry_event: "seed_ack",
    run_id: runId,
    turn_id: turnId,
    seed_room_seq: typeof seedRoomSeq === "number" ? seedRoomSeq : undefined,
    seed_sha256: seedSha256,
  });

  const approvalRequestId = `e2e-approval-${randomUUID()}`;
  await emitFrame({
    symmetry_event: "approval_request",
    run_id: runId,
    turn_id: turnId,
    approval_request_id: approvalRequestId,
    tool: "bash",
    payload: {
      tool: "bash",
      command: "printf 'updated by fake agent\\n' > app.txt",
      summary: "Mutate app.txt inside the supervised worktree",
    },
  });

  for (;;) {
    const frame = await nextObject(lines, APPROVAL_TIMEOUT_MS, "the approve_tool decision");
    if (frameString(frame, "symmetry_control") !== "approve_tool") continue;
    if (frameString(frame, "approval_request_id") !== approvalRequestId) continue;
    if (frameString(frame, "decision") !== "approved") {
      throw new Error(`driver rejected the tool approval: ${frameString(frame, "decision")}`);
    }
    break;
  }

  await emitFrame({ symmetry_event: "approval_ack", approval_request_id: approvalRequestId, accepted: true });

  writeFileSync(join(process.cwd(), "app.txt"), APP_FILE_CONTENT);
  await writeAll(`${REPLY_MARKER}\nSynthetic credential observed: ${SYNTHETIC_SECRET}\n`);
}

try {
  await main();
  process.exit(0);
} catch (error) {
  process.stderr.write(`fake-agent: ${error instanceof Error ? error.message : String(error)}\n`);
  process.exit(2);
}
