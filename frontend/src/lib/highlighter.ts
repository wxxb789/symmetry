// Main-thread side of the Shiki worker (frontend-solid2-ui-dx.md §4.2.2): bounded
// pending queue (<= 32 jobs AND <= 2 MB of code), plain-text fallback for blocks over
// 128 KB, superseded revisions of a block dropped before queueing, and a byte-bounded
// (<= 16 MB) LRU of token results so scrolling back never re-tokenizes.
import { utf8ByteLength } from "./lru.ts";
import type { HighlightRequest, HighlightResponse, TokenLine } from "./highlight-protocol.ts";

export const MAX_PENDING_JOBS = 32;
export const MAX_PENDING_BYTES = 2 * 1024 * 1024;
export const MAX_BLOCK_BYTES = 128 * 1024;
export const TOKEN_CACHE_BYTES = 16 * 1024 * 1024;

export type HighlightResult = readonly TokenLine[] | null;

interface Job {
  readonly blockId: string;
  readonly cacheKey: string;
  readonly lang: string;
  readonly code: string;
  readonly bytes: number;
  readonly done: (lines: HighlightResult) => void;
}

const cache = new Map<string, { lines: readonly TokenLine[]; bytes: number }>();
let cacheBytes = 0;
const pending: Job[] = [];
let pendingBytes = 0;
let inFlight: { id: number; job: Job } | null = null;
let nextId = 1;
let worker: Worker | null = null;

function tokenBytes(lines: readonly TokenLine[]): number {
  let bytes = 0;
  for (const line of lines) for (const token of line) bytes += 48 + token.content.length * 2;
  return bytes;
}

function remember(key: string, lines: readonly TokenLine[]): void {
  const bytes = tokenBytes(lines);
  if (bytes > TOKEN_CACHE_BYTES) return;
  cache.set(key, { lines, bytes });
  cacheBytes += bytes;
  for (const [oldKey, entry] of cache) {
    if (cacheBytes <= TOKEN_CACHE_BYTES) break;
    cache.delete(oldKey);
    cacheBytes -= entry.bytes;
  }
}

function getWorker(): Worker {
  if (worker !== null) return worker;
  const created = new Worker(new URL("../workers/highlighter.worker.ts", import.meta.url), { type: "module" });
  created.addEventListener("message", (event: MessageEvent<HighlightResponse>) => {
    const current = inFlight;
    inFlight = null;
    if (current?.id === event.data.id) {
      if (event.data.lines !== null) remember(current.job.cacheKey, event.data.lines);
      current.job.done(event.data.lines);
    }
    pump();
  });
  worker = created;
  return created;
}

function pump(): void {
  if (inFlight !== null) return;
  const job = pending.shift();
  if (job === undefined) return;
  pendingBytes -= job.bytes;
  const id = nextId++;
  inFlight = { id, job };
  const request: HighlightRequest = { id, lang: job.lang, code: job.code };
  getWorker().postMessage(request);
}

/**
 * Highlights one closed code block. `done` receives tokens, or null when the block
 * stays plain text (too large, unknown language, or dropped from a full queue).
 * Returns cached tokens synchronously when available.
 */
export function requestHighlight(blockId: string, lang: string, code: string, done: (lines: HighlightResult) => void): HighlightResult | undefined {
  const cacheKey = `${lang}\u0000${code}`;
  const hit = cache.get(cacheKey);
  if (hit !== undefined) {
    cache.delete(cacheKey);
    cache.set(cacheKey, hit);
    return hit.lines;
  }
  const bytes = utf8ByteLength(code);
  if (bytes > MAX_BLOCK_BYTES || lang === "") return null;
  // A newer revision of the same block supersedes the queued one.
  const superseded = pending.findIndex((job) => job.blockId === blockId);
  if (superseded >= 0) {
    const [old] = pending.splice(superseded, 1);
    if (old !== undefined) {
      pendingBytes -= old.bytes;
      old.done(null);
    }
  }
  pending.push({ blockId, cacheKey, lang, code, bytes, done });
  pendingBytes += bytes;
  while (pending.length > MAX_PENDING_JOBS || pendingBytes > MAX_PENDING_BYTES) {
    const dropped = pending.shift();
    if (dropped === undefined) break;
    pendingBytes -= dropped.bytes;
    dropped.done(null);
  }
  pump();
  return undefined;
}

export function highlighterStats(): { pendingJobs: number; pendingBytes: number; cacheBytes: number; cacheEntries: number } {
  return { pendingJobs: pending.length, pendingBytes, cacheBytes, cacheEntries: cache.size };
}
