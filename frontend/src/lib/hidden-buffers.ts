import { utf8ByteLength } from "./lru.ts";
import type { TokenDelta } from "./wire-schemas.ts";

export type TurnKey = string;
export const turnKey = (runId: string, turnId: string): TurnKey => `${runId}:${turnId}`;

export interface StreamBuffer {
  readonly key: TurnKey;
  readonly runId: string;
  readonly turnId: string;
  text: string;
  lastChunkSeq: number;
  incarnation: number;
  /** A chunk was lost; the text stops at the gap until the turn's final room event replaces it. */
  incomplete: boolean;
}

export type DeltaOutcome =
  | "applied"
  | "coalesced"
  | "duplicate"
  | "inactive"
  | "finalized"
  | "invalidated"
  | "overflow"
  | "buffered"
  | "gap";

/** Aggregate bytes and chunks held for all turns while the tab is hidden. */
export const HIDDEN_BUFFER_CAP_BYTES = 256 * 1024;
export const HIDDEN_BUFFER_MAX_CHUNKS = 4096;

export interface HiddenBuffer {
  readonly chunks: string[];
  bytes: number;
  lastChunkSeq: number;
  incarnation: number;
  reset: boolean;
  incomplete: boolean;
  readonly runId: string;
  readonly turnId: string;
}

/** The on-screen stream a hidden buffer continues from. */
export interface VisibleStream {
  readonly lastChunkSeq: number;
  readonly incarnation: number;
  readonly incomplete: boolean;
}

export type CoalesceOutcome = "coalesced" | "duplicate" | "gap" | "overflow";

export type ChunkTransition =
  | { readonly action: "duplicate" }
  | { readonly action: "gap" }
  | { readonly action: "apply"; readonly reset: boolean; readonly nextInc: number };

/** Pure incarnation/reset/sequence check shared by visible and hidden token stream buffers. */
export function evaluateChunkTransition(
  delta: TokenDelta,
  lastSeq: number,
  lastInc: number,
  incomplete: boolean,
): ChunkTransition {
  const inc = delta.producer_incarnation ?? 0;
  let last = lastSeq;
  let reset = false;
  let nextInc = lastInc;

  if (inc > 0 && lastInc > 0 && inc < lastInc) return { action: "duplicate" };
  if (delta.reset === true) {
    if (lastInc > 0 && inc <= lastInc) return { action: "duplicate" };
    if (delta.chunk_seq !== 1) return { action: "gap" };
    last = 0;
    reset = true;
    if (inc > 0) nextInc = inc;
  } else if (inc > 0 && lastInc > 0 && inc > lastInc) {
    if (delta.chunk_seq !== 1) return { action: "gap" };
    last = 0;
    reset = true;
    nextInc = inc;
  } else if (inc > 0 && lastInc === 0) {
    nextInc = inc;
  }

  if (delta.chunk_seq <= last) return { action: "duplicate" };
  if (!reset && incomplete) return { action: "gap" };
  if (delta.chunk_seq !== last + 1) return { action: "gap" };
  return { action: "apply", reset, nextInc };
}

/** Token chunks coalesced per turn while the tab is hidden, bounded in aggregate bytes and chunks. */
export class HiddenBuffers {
  bytes = 0;
  chunks = 0;
  private readonly buffers = new Map<string, HiddenBuffer>();

  /** Admits only the next `chunk_seq`; `overflow` means a cap was hit and every buffer was dropped. */
  coalesce(key: string, delta: TokenDelta, visible: VisibleStream | undefined): CoalesceOutcome {
    let buffer = this.buffers.get(key);
    const last = buffer?.lastChunkSeq ?? visible?.lastChunkSeq ?? 0;
    const lastInc = buffer?.incarnation ?? visible?.incarnation ?? 0;
    const incomplete = buffer !== undefined ? buffer.incomplete : visible?.incomplete === true;
    const transition = evaluateChunkTransition(delta, last, lastInc, incomplete);
    if (transition.action === "duplicate") return "duplicate";
    if (transition.action === "gap") {
      if (buffer === undefined) {
        this.buffers.set(key, {
          chunks: [],
          bytes: 0,
          lastChunkSeq: last,
          incarnation: lastInc,
          reset: false,
          incomplete: true,
          runId: delta.run_id,
          turnId: delta.turn_id,
        });
      } else {
        buffer.incomplete = true;
      }
      return "gap";
    }
    const { reset: resetStream, nextInc } = transition;
    if (buffer === undefined) {
      buffer = {
        chunks: [],
        bytes: 0,
        lastChunkSeq: last,
        incarnation: nextInc,
        reset: resetStream,
        incomplete: false,
        runId: delta.run_id,
        turnId: delta.turn_id,
      };
      this.buffers.set(key, buffer);
    } else if (resetStream) {
      this.bytes -= buffer.bytes;
      this.chunks -= buffer.chunks.length;
      buffer.chunks.length = 0;
      buffer.bytes = 0;
      buffer.lastChunkSeq = 0;
      buffer.incomplete = false;
      buffer.reset = true;
    }
    buffer.incarnation = nextInc;
    const bytes = utf8ByteLength(delta.text);
    if (bytes > 0) {
      if (this.bytes + bytes > HIDDEN_BUFFER_CAP_BYTES || this.chunks >= HIDDEN_BUFFER_MAX_CHUNKS) {
        this.clear();
        return "overflow";
      }
      buffer.chunks.push(delta.text);
      buffer.bytes += bytes;
      this.bytes += bytes;
      this.chunks += 1;
    }
    buffer.lastChunkSeq = delta.chunk_seq;
    return "coalesced";
  }

  keys(): MapIterator<string> {
    return this.buffers.keys();
  }

  drop(key: string): void {
    const buffer = this.buffers.get(key);
    if (buffer === undefined) return;
    this.buffers.delete(key);
    this.bytes -= buffer.bytes;
    this.chunks -= buffer.chunks.length;
  }

  incarnationOf(key: string): number {
    return this.buffers.get(key)?.incarnation ?? 0;
  }

  /** Removes and returns every buffer. */
  take(): [string, HiddenBuffer][] {
    const all = [...this.buffers];
    this.clear();
    return all;
  }

  clear(): void {
    this.buffers.clear();
    this.bytes = 0;
    this.chunks = 0;
  }
}
