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
  /** A chunk was lost; the text stops at the gap until the turn's final room event replaces it. */
  incomplete: boolean;
}

export type DeltaOutcome =
  | "applied"
  | "coalesced"
  | "duplicate"
  | "inactive"
  | "finalized"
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
  incomplete: boolean;
  readonly runId: string;
  readonly turnId: string;
}

/** The on-screen stream a hidden buffer continues from. */
export interface VisibleStream {
  readonly lastChunkSeq: number;
  readonly incomplete: boolean;
}

export type CoalesceOutcome = "coalesced" | "duplicate" | "gap" | "overflow";

export type ChunkTransition =
  | { readonly action: "duplicate" }
  | { readonly action: "gap" }
  | { readonly action: "apply" };

/** Pure sequence check shared by visible and hidden token stream buffers. */
export function evaluateChunkTransition(
  delta: TokenDelta,
  lastSeq: number,
  incomplete: boolean,
): ChunkTransition {
  if (delta.chunk_seq <= lastSeq) return { action: "duplicate" };
  if (incomplete) return { action: "gap" };
  if (delta.chunk_seq !== lastSeq + 1) return { action: "gap" };
  return { action: "apply" };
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
    const incomplete = buffer !== undefined ? buffer.incomplete : visible?.incomplete === true;
    const transition = evaluateChunkTransition(delta, last, incomplete);
    if (transition.action === "duplicate") return "duplicate";
    if (transition.action === "gap") {
      if (buffer === undefined) {
        this.buffers.set(key, {
          chunks: [],
          bytes: 0,
          lastChunkSeq: last,
          incomplete: true,
          runId: delta.run_id,
          turnId: delta.turn_id,
        });
      } else {
        buffer.incomplete = true;
      }
      return "gap";
    }
    if (buffer === undefined) {
      buffer = {
        chunks: [],
        bytes: 0,
        lastChunkSeq: last,
        incomplete: false,
        runId: delta.run_id,
        turnId: delta.turn_id,
      };
      this.buffers.set(key, buffer);
    }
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
