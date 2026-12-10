import { utf8ByteLength } from "./lru.ts";
import type { TokenDelta } from "./wire-schemas.ts";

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

/** Token chunks coalesced per turn while the tab is hidden, bounded in aggregate bytes and chunks. */
export class HiddenBuffers {
  bytes = 0;
  chunks = 0;
  private readonly buffers = new Map<string, HiddenBuffer>();

  /** Admits only the next `chunk_seq`; `overflow` means a cap was hit and every buffer was dropped. */
  coalesce(key: string, delta: TokenDelta, visible: VisibleStream | undefined): CoalesceOutcome {
    let buffer = this.buffers.get(key);
    const last = buffer?.lastChunkSeq ?? visible?.lastChunkSeq ?? 0;
    if (delta.chunk_seq <= last) return "duplicate";
    if (visible?.incomplete === true || buffer?.incomplete === true) return "gap";
    if (buffer === undefined) {
      buffer = { chunks: [], bytes: 0, lastChunkSeq: last, incomplete: false, runId: delta.run_id, turnId: delta.turn_id };
      this.buffers.set(key, buffer);
    }
    if (delta.chunk_seq !== last + 1) {
      buffer.incomplete = true;
      return "gap";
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
