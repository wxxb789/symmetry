import { utf8ByteLength } from "./lru.ts";
import type { HighlightRequest, HighlightResponse, TokenLine } from "./highlight-protocol.ts";

/** Bounds on queued plus dispatched work (the job inside the Worker counts too). */
export const MAX_PENDING_JOBS = 32;
export const MAX_PENDING_BYTES = 2 * 1024 * 1024;
export const MAX_BLOCK_BYTES = 128 * 1024;
export const TOKEN_CACHE_BYTES = 16 * 1024 * 1024;
/** Consecutive Worker crashes after which code blocks stay plain for the rest of the session. */
const MAX_WORKER_FAILURES = 3;

export type HighlightResult = readonly TokenLine[] | null;

interface Job {
  readonly blockId: string;
  readonly cacheKey: string;
  readonly lang: string;
  readonly code: string;
  readonly bytes: number;
  readonly done: (lines: HighlightResult) => void;
  /** The requesting block unmounted: the result only settles the cache and the slot. */
  withdrawn: boolean;
}

export interface HighlightTicket {
  /** Tokens available synchronously from the cache; null when the block stays plain; undefined when queued. */
  readonly cached: HighlightResult | undefined;
  /** Withdraws a queued job, or detaches the callback of a dispatched one. */
  readonly cancel: () => void;
}

const cache = new Map<string, { lines: readonly TokenLine[]; bytes: number }>();
let cacheBytes = 0;
const pending: Job[] = [];
let pendingBytes = 0;
let inFlight: { readonly id: number; readonly job: Job } | null = null;
let nextId = 1;
let dispatched = 0;
let worker: Worker | null = null;
let workerFailures = 0;

function tokenBytes(lines: readonly TokenLine[]): number {
  let bytes = 0;
  for (const line of lines) for (const token of line) bytes += 48 + token.content.length * 2;
  return bytes;
}

function remember(key: string, lines: readonly TokenLine[]): void {
  const bytes = tokenBytes(lines);
  if (bytes > TOKEN_CACHE_BYTES) return;
  const existing = cache.get(key);
  if (existing !== undefined) {
    cache.delete(key);
    cacheBytes -= existing.bytes;
  }
  cache.set(key, { lines, bytes });
  cacheBytes += bytes;
  for (const [oldKey, entry] of cache) {
    if (cacheBytes <= TOKEN_CACHE_BYTES) break;
    cache.delete(oldKey);
    cacheBytes -= entry.bytes;
  }
}

/** Releases the Worker slot for `id` (a reply, or a failure that produced none) and dispatches the next job. */
function settle(id: number, lines: HighlightResult): void {
  const current = inFlight;
  if (current?.id !== id) return;
  inFlight = null;
  if (lines !== null) remember(current.job.cacheKey, lines);
  if (!current.job.withdrawn) current.job.done(lines);
  pump();
}

function getWorker(): Worker | null {
  if (worker !== null || workerFailures >= MAX_WORKER_FAILURES) return worker;
  const created = new Worker(new URL("../workers/highlighter.worker.ts", import.meta.url), { type: "module" });
  created.addEventListener("message", (event: MessageEvent<HighlightResponse>) => {
    workerFailures = 0;
    settle(event.data.id, event.data.lines);
  });
  created.addEventListener("messageerror", () => {
    if (inFlight !== null) settle(inFlight.id, null);
  });
  created.addEventListener("error", (event) => {
    event.preventDefault();
    workerFailures += 1;
    created.terminate();
    if (worker === created) worker = null;
    if (inFlight !== null) settle(inFlight.id, null);
  });
  worker = created;
  return created;
}

function pump(): void {
  while (inFlight === null) {
    const job = pending.shift();
    if (job === undefined) return;
    pendingBytes -= job.bytes;
    const target = getWorker();
    if (target === null) {
      job.done(null);
      continue;
    }
    const id = nextId++;
    inFlight = { id, job };
    dispatched += 1;
    const request: HighlightRequest = { id, lang: job.lang, code: job.code };
    target.postMessage(request);
  }
}

function dropPending(index: number): Job | undefined {
  const [job] = pending.splice(index, 1);
  if (job !== undefined) pendingBytes -= job.bytes;
  return job;
}

/**
 * Highlights one closed code block. `done` receives tokens, or null when the block stays plain text
 * (too large, unknown language, a failed job, or dropped from a full queue).
 */
export function requestHighlight(blockId: string, lang: string, code: string, done: (lines: HighlightResult) => void): HighlightTicket {
  const cacheKey = `${lang}\u0000${code}`;
  const hit = cache.get(cacheKey);
  if (hit !== undefined) {
    cache.delete(cacheKey);
    cache.set(cacheKey, hit);
    return { cached: hit.lines, cancel: () => undefined };
  }
  const bytes = utf8ByteLength(code);
  if (bytes > MAX_BLOCK_BYTES || lang === "") return { cached: null, cancel: () => undefined };
  const superseded = pending.findIndex((job) => job.blockId === blockId);
  if (superseded >= 0) dropPending(superseded)?.done(null);
  const job: Job = { blockId, cacheKey, lang, code, bytes, done, withdrawn: false };
  pending.push(job);
  pendingBytes += bytes;
  while (pending.length + (inFlight === null ? 0 : 1) > MAX_PENDING_JOBS || pendingBytes + (inFlight?.job.bytes ?? 0) > MAX_PENDING_BYTES) {
    const dropped = dropPending(0);
    if (dropped === undefined) break;
    dropped.done(null);
  }
  pump();
  return {
    cached: undefined,
    cancel: () => {
      job.withdrawn = true;
      const index = pending.indexOf(job);
      if (index >= 0) dropPending(index);
    },
  };
}

export function highlighterStats(): { pendingJobs: number; pendingBytes: number; inFlight: boolean; dispatched: number; cacheBytes: number; cacheEntries: number } {
  return { pendingJobs: pending.length, pendingBytes, inFlight: inFlight !== null, dispatched, cacheBytes, cacheEntries: cache.size };
}
