// Gap-safe WorkroomChannel reducer (frontend-solid2-ui-dx.md §4.1–§4.2).
//
// This module owns the client's view of one `workroom:<id>` room_seq stream and
// nothing else: it is plain TypeScript with no Solid dependency so the property
// suite drives the exact reducer the app runs. Side effects (joins, the 250 ms gap
// timer, HTTP catch-up) go out through `ChannelHost`; the Solid adapter in
// workroom-store.ts pulls changes through the revision counters and
// `takeDirtyStreams()`.
//
// Invariants:
// - `contiguousSeq` only advances by exactly one applied sequence at a time; a
//   frame beyond `contiguousSeq + 1` waits in `pendingOutOfOrder` (<= 64).
// - Live chunks are admitted only for active, non-finalized turns.
// - Authority (`driver`, execution mode) changes only from a room event or a
//   server CAS receipt; a pending or rejected command never mutates it.

import { LruSet, utf8ByteLength } from "./lru.ts";
import type {
  CommandReceipt,
  CommandRejection,
  DriverState,
  JoinDelta,
  JoinReply,
  JoinSnapshot,
  RoomEvent,
  SequencedFrame,
  TakeoverOutcome,
  TokenDelta,
  TurnRef,
} from "./wire-schemas.ts";

export const OUT_OF_ORDER_CAP = 64;
export const GAP_TIMEOUT_MS = 250;
export const FINALIZED_TURNS_CAP = 2048;
export const HIDDEN_BUFFER_CAP_BYTES = 256 * 1024;
export const WINDOW_MAX_EVENTS = 600;
export const WINDOW_MAX_BYTES = 8 * 1024 * 1024;
const JOIN_BUFFER_CAP = 1024;

export type TurnKey = string;
export const turnKey = (runId: string, turnId: string): TurnKey => `${runId}:${turnId}`;

export type TimelineEntry =
  | { readonly type: "event"; readonly key: string; readonly seq: number; readonly event: RoomEvent; readonly bytes: number }
  | { readonly type: "tombstone"; readonly key: string; readonly seq: number; readonly bytes: number };

export type CommandKind = "post_message" | "take_driver" | "pause_takeover" | "approve_tool" | "switch_agent";
export type CommandStatus = "pending" | "synced" | "rejected";

export interface CommandEntry {
  readonly clientMsgId: string;
  readonly kind: CommandKind;
  readonly body: string | null;
  readonly status: CommandStatus;
  readonly reason: CommandRejection["error"] | null;
  /** Mode 3 external-effect outcome reported with a takeover receipt. */
  readonly outcome: TakeoverOutcome | null;
  readonly seq: number | null;
}

export interface StreamBuffer {
  readonly key: TurnKey;
  readonly runId: string;
  readonly turnId: string;
  text: string;
  lastChunkSeq: number;
}

export interface ChannelHost {
  /** Join (or rejoin) `workroom:<id>` with these parameters; the reply goes to `applyJoinReply`. */
  join(afterSeq: number, redactionVersion: number): void;
  armGapTimer(ms: number): void;
  cancelGapTimer(): void;
  /** `GET /api/v2/workrooms/:id/events?after_seq=&to_seq=`; the page goes to `applyCatchUp`. */
  fetchGap(afterSeq: number, toSeq: number): void;
}

export type DeltaOutcome = "applied" | "coalesced" | "duplicate" | "inactive" | "finalized" | "overflow" | "buffered";

type JoinBuffered =
  | { readonly t: "frame"; readonly frame: SequencedFrame }
  | { readonly t: "started"; readonly ref: TurnRef }
  | { readonly t: "delta"; readonly delta: TokenDelta }
  | { readonly t: "ended"; readonly ref: TurnRef };

interface HiddenBuffer {
  chunks: string[];
  bytes: number;
  lastChunkSeq: number;
  readonly runId: string;
  readonly turnId: string;
}

const isTombstone = (frame: SequencedFrame): frame is Extract<SequencedFrame, { kind: "quarantined_tombstone" }> =>
  frame.kind === "quarantined_tombstone";

const FINALIZING_KINDS: Partial<Record<RoomEvent["kind"], true>> = { message: true, held_draft: true, switch_receipt: true };

function toEntry(frame: SequencedFrame): TimelineEntry {
  if (isTombstone(frame)) return { type: "tombstone", key: frame.redacted_event_id, seq: frame.seq, bytes: 64 };
  return { type: "event", key: frame.id, seq: frame.seq, event: frame, bytes: estimateEventBytes(frame) };
}

function estimateEventBytes(event: RoomEvent): number {
  const body = event.payload["body"];
  return 256 + (typeof body === "string" ? utf8ByteLength(body) : 512);
}

export class WorkroomChannel {
  phase: "idle" | "joining" | "live" = "idle";
  cutSeq = 0;
  contiguousSeq = 0;
  maxSeenSeq = 0;
  redactionVersion = 0;
  driver: DriverState | null = null;
  /** Latest plan payload (snapshot `plan`, then `plan_updated` events); rendered, never interpreted. */
  plan: unknown = null;
  /** Snapshot `worktree_claim` (writer-lock telemetry). */
  worktreeClaim: unknown = null;
  /** Timeline window, ascending by seq (<= WINDOW_MAX_EVENTS and <= WINDOW_MAX_BYTES). */
  entries: TimelineEntry[] = [];
  windowBytes = 0;
  /** Newer events exist beyond the window's end (the user is reading history). */
  hasNewer = false;
  /** The window should keep the newest events (user pinned to the tail). */
  followTail = true;
  readonly pendingOutOfOrder = new Map<number, SequencedFrame>();
  readonly activeTurns = new Set<TurnKey>();
  readonly finalizedTurns = new LruSet<TurnKey>(FINALIZED_TURNS_CAP);
  readonly streamingBuffers = new Map<TurnKey, StreamBuffer>();
  readonly commands = new Map<string, CommandEntry>();
  hidden = false;
  needsSnapshotOnVisible = false;
  /** Bumped on every change to `entries`, `commands`, `driver` or stream membership. */
  revision = 0;

  private gapTimerArmed = false;
  private catchUpInFlight = false;
  private joinBuffer: JoinBuffered[] = [];
  private joinBufferOverflowed = false;
  private readonly hiddenBuffers = new Map<TurnKey, HiddenBuffer>();
  private readonly dirtyStreams = new Set<TurnKey>();

  constructor(private readonly host: ChannelHost) {}

  /** Connects or reconnects; reconnects always resume from `contiguousSeq`. */
  connect(): void {
    this.startJoin(this.contiguousSeq);
  }

  applyJoinReply(reply: JoinReply): void {
    if (this.phase !== "joining") return;
    const buffered = this.joinBuffer;
    const overflowed = this.joinBufferOverflowed;
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    if (reply.mode === "snapshot") this.applySnapshot(reply);
    else if (!this.applyDelta(reply)) return;
    this.phase = "live";
    if (overflowed) {
      this.resnapshot();
      return;
    }
    for (const item of buffered) {
      if (item.t === "frame") this.receiveFrame(item.frame);
      else if (item.t === "started") this.receiveTurnStarted(item.ref);
      else if (item.t === "delta") this.receiveTokenDelta(item.delta);
      else this.receiveTurnEnded(item.ref);
    }
  }

  receiveFrame(frame: SequencedFrame): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "frame", frame });
      return;
    }
    if (this.phase === "idle" || frame.seq <= this.contiguousSeq) return;
    this.maxSeenSeq = Math.max(this.maxSeenSeq, frame.seq);
    if (frame.seq === this.contiguousSeq + 1) {
      this.applySequenced(frame);
      this.drainPending();
      return;
    }
    this.pendingOutOfOrder.set(frame.seq, frame);
    if (this.pendingOutOfOrder.size > OUT_OF_ORDER_CAP) {
      if (this.hidden) this.markHiddenGap();
      else this.resnapshot();
      return;
    }
    if (this.hidden) {
      this.markHiddenGap();
      return;
    }
    if (!this.gapTimerArmed && !this.catchUpInFlight) {
      this.gapTimerArmed = true;
      this.host.armGapTimer(GAP_TIMEOUT_MS);
    }
  }

  gapTimerFired(): void {
    this.gapTimerArmed = false;
    if (this.phase !== "live" || this.pendingOutOfOrder.size === 0 || this.catchUpInFlight) return;
    this.catchUpInFlight = true;
    this.host.fetchGap(this.contiguousSeq, this.maxSeenSeq);
  }

  applyCatchUp(frames: readonly SequencedFrame[]): void {
    this.catchUpInFlight = false;
    if (this.phase !== "live") return;
    for (const frame of frames) this.receiveFrame(frame);
    // A catch-up page that still leaves the gap open cannot be trusted to close it.
    if (this.pendingOutOfOrder.size > 0) this.resnapshot();
  }

  catchUpFailed(): void {
    this.catchUpInFlight = false;
    if (this.phase === "live" && this.pendingOutOfOrder.size > 0) this.resnapshot();
  }

  receiveTurnStarted(ref: TurnRef): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "started", ref });
      return;
    }
    const key = turnKey(ref.run_id, ref.turn_id);
    if (this.finalizedTurns.has(key) || this.activeTurns.has(key)) return;
    this.activeTurns.add(key);
    this.revision += 1;
  }

  receiveTurnEnded(ref: TurnRef): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "ended", ref });
      return;
    }
    this.finalize(turnKey(ref.run_id, ref.turn_id));
  }

  receiveTokenDelta(delta: TokenDelta): DeltaOutcome {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "delta", delta });
      return "buffered";
    }
    const key = turnKey(delta.run_id, delta.turn_id);
    if (this.finalizedTurns.has(key)) return "finalized";
    if (!this.activeTurns.has(key)) return "inactive";
    if (this.hidden) return this.coalesceHidden(key, delta);
    let buffer = this.streamingBuffers.get(key);
    if (buffer !== undefined && delta.chunk_seq <= buffer.lastChunkSeq) return "duplicate";
    if (buffer === undefined) {
      buffer = { key, runId: delta.run_id, turnId: delta.turn_id, text: "", lastChunkSeq: -1 };
      this.streamingBuffers.set(key, buffer);
      this.revision += 1;
    }
    buffer.text += delta.text;
    buffer.lastChunkSeq = delta.chunk_seq;
    this.dirtyStreams.add(key);
    return "applied";
  }

  /** Stream keys whose text changed since the last call (one rAF flush). */
  takeDirtyStreams(): TurnKey[] {
    if (this.dirtyStreams.size === 0) return [];
    const keys = [...this.dirtyStreams];
    this.dirtyStreams.clear();
    return keys;
  }

  setHidden(hidden: boolean): void {
    if (hidden === this.hidden) return;
    this.hidden = hidden;
    if (hidden) {
      if (this.gapTimerArmed) {
        this.gapTimerArmed = false;
        this.host.cancelGapTimer();
        this.needsSnapshotOnVisible = true;
      }
      return;
    }
    const overflowed = this.needsSnapshotOnVisible;
    this.needsSnapshotOnVisible = false;
    const buffers = [...this.hiddenBuffers.entries()];
    this.hiddenBuffers.clear();
    if (overflowed) {
      this.resnapshot();
      return;
    }
    for (const [key, hiddenBuffer] of buffers) {
      if (!this.activeTurns.has(key) || this.finalizedTurns.has(key)) continue;
      let buffer = this.streamingBuffers.get(key);
      if (buffer === undefined) {
        buffer = { key, runId: hiddenBuffer.runId, turnId: hiddenBuffer.turnId, text: "", lastChunkSeq: -1 };
        this.streamingBuffers.set(key, buffer);
        this.revision += 1;
      }
      buffer.text += hiddenBuffer.chunks.join("");
      buffer.lastChunkSeq = hiddenBuffer.lastChunkSeq;
      this.dirtyStreams.add(key);
    }
  }

  /** Registers an optimistic command; a repeated `clientMsgId` returns the original entry. */
  beginCommand(kind: CommandKind, clientMsgId: string, body: string | null = null): CommandEntry {
    const existing = this.commands.get(clientMsgId);
    if (existing !== undefined) return existing;
    const entry: CommandEntry = { clientMsgId, kind, body, status: "pending", reason: null, outcome: null, seq: null };
    this.commands.set(clientMsgId, entry);
    this.revision += 1;
    return entry;
  }

  commandAccepted(receipt: CommandReceipt): void {
    const entry = this.commands.get(receipt.client_msg_id);
    if (entry === undefined || entry.status === "rejected") return;
    this.commands.set(receipt.client_msg_id, {
      ...entry,
      status: "synced",
      seq: receipt.seq ?? entry.seq,
      outcome: receipt.intent_outcome ?? entry.outcome,
    });
    if (receipt.driver !== undefined) this.adoptDriver(receipt.driver);
    this.revision += 1;
  }

  commandRejected(rejection: CommandRejection): void {
    const entry = this.commands.get(rejection.client_msg_id);
    if (entry?.status !== "pending") return;
    this.commands.set(rejection.client_msg_id, { ...entry, status: "rejected", reason: rejection.error });
    this.revision += 1;
  }

  /** Older history page ending right before the window start. */
  prependHistory(frames: readonly SequencedFrame[]): void {
    const first = this.entries[0];
    if (first === undefined) return;
    const older = frames.filter((frame) => frame.seq < first.seq).toSorted((a, b) => a.seq - b.seq);
    const last = older.at(-1);
    if (last === undefined || last.seq !== first.seq - 1) return;
    const added = older.map(toEntry);
    this.entries = [...added, ...this.entries];
    for (const entry of added) this.windowBytes += entry.bytes;
    this.followTail = false;
    this.trimWindow("end");
    this.revision += 1;
  }

  /** Newer history page starting right after the window end while `hasNewer`. */
  appendHistory(frames: readonly SequencedFrame[]): void {
    const last = this.entries.at(-1);
    if (last === undefined || !this.hasNewer) return;
    const newer = frames
      .filter((frame) => frame.seq > last.seq && frame.seq <= this.contiguousSeq)
      .toSorted((a, b) => a.seq - b.seq);
    const head = newer[0];
    if (head === undefined || head.seq !== last.seq + 1) return;
    const added = newer.map(toEntry);
    this.entries = [...this.entries, ...added];
    for (const entry of added) this.windowBytes += entry.bytes;
    const tail = this.entries.at(-1);
    this.hasNewer = tail !== undefined && tail.seq < this.contiguousSeq;
    this.trimWindow("start");
    this.revision += 1;
  }

  setFollowTail(follow: boolean): void {
    this.followTail = follow;
  }

  private startJoin(afterSeq: number): void {
    this.phase = "joining";
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    this.clearGapState();
    this.host.join(afterSeq, this.redactionVersion);
  }

  private resnapshot(): void {
    this.startJoin(0);
  }

  private clearGapState(): void {
    this.pendingOutOfOrder.clear();
    this.catchUpInFlight = false;
    if (this.gapTimerArmed) {
      this.gapTimerArmed = false;
      this.host.cancelGapTimer();
    }
  }

  private bufferDuringJoin(item: JoinBuffered): void {
    if (this.joinBuffer.length >= JOIN_BUFFER_CAP) {
      this.joinBufferOverflowed = true;
      return;
    }
    this.joinBuffer.push(item);
  }

  private markHiddenGap(): void {
    this.needsSnapshotOnVisible = true;
  }

  private applySnapshot(snapshot: JoinSnapshot): void {
    const S = snapshot.cut_seq;
    this.cutSeq = S;
    this.contiguousSeq = S;
    this.maxSeenSeq = S;
    this.redactionVersion = snapshot.redaction_version;
    this.driver = snapshot.driver;
    this.plan = snapshot.plan;
    this.worktreeClaim = snapshot.worktree_claim;
    this.entries = snapshot.recent_events
      .filter((frame) => frame.seq <= S)
      .toSorted((a, b) => a.seq - b.seq)
      .map(toEntry);
    this.windowBytes = this.entries.reduce((sum, entry) => sum + entry.bytes, 0);
    this.hasNewer = false;
    this.followTail = true;
    this.trimWindow("start");
    for (const ref of snapshot.finalized_turns) this.finalizedTurns.add(turnKey(ref.run_id, ref.turn_id));
    for (const entry of this.entries) {
      if (entry.type === "event") this.reconcileFromEvent(entry.event);
    }
    this.reconcileActiveTurns(snapshot.active_turns);
    this.revision += 1;
  }

  /** Returns false when the delta could not be applied and a snapshot was requested instead. */
  private applyDelta(delta: JoinDelta): boolean {
    if (delta.cut_seq < this.contiguousSeq) {
      this.resnapshot();
      return false;
    }
    this.cutSeq = delta.cut_seq;
    this.phase = "live";
    const frames = delta.events
      .filter((frame) => frame.seq > this.contiguousSeq && frame.seq <= delta.cut_seq)
      .toSorted((a, b) => a.seq - b.seq);
    for (const frame of frames) {
      if (frame.seq !== this.contiguousSeq + 1) break;
      this.maxSeenSeq = Math.max(this.maxSeenSeq, frame.seq);
      this.applySequenced(frame);
      // applySequenced may resnapshot (redaction_version jump); TS keeps the narrowed phase.
      // eslint-disable-next-line @typescript-eslint/no-unnecessary-condition
      if (this.phase !== "live") return false;
    }
    if (this.contiguousSeq !== delta.cut_seq || this.redactionVersion !== delta.redaction_version) {
      this.resnapshot();
      return false;
    }
    this.reconcileActiveTurns(delta.active_turns);
    this.revision += 1;
    return true;
  }

  private reconcileActiveTurns(active: readonly TurnRef[]): void {
    this.activeTurns.clear();
    for (const ref of active) {
      const key = turnKey(ref.run_id, ref.turn_id);
      if (!this.finalizedTurns.has(key)) this.activeTurns.add(key);
    }
    for (const key of this.streamingBuffers.keys()) {
      if (!this.activeTurns.has(key)) {
        this.streamingBuffers.delete(key);
        this.dirtyStreams.delete(key);
      }
    }
    for (const key of this.hiddenBuffers.keys()) {
      if (!this.activeTurns.has(key)) this.hiddenBuffers.delete(key);
    }
  }

  private drainPending(): void {
    for (;;) {
      const next = this.pendingOutOfOrder.get(this.contiguousSeq + 1);
      if (next === undefined) break;
      this.pendingOutOfOrder.delete(next.seq);
      this.applySequenced(next);
    }
    if (this.pendingOutOfOrder.size === 0 && this.gapTimerArmed) {
      this.gapTimerArmed = false;
      this.host.cancelGapTimer();
    }
  }

  private applySequenced(frame: SequencedFrame): void {
    this.contiguousSeq = frame.seq;
    if (!isTombstone(frame)) {
      this.reconcileFromEvent(frame);
      if (frame.kind === "redaction_applied" && !this.applyRedaction(frame)) return;
    }
    this.appendToWindow(toEntry(frame));
    this.revision += 1;
  }

  private appendToWindow(entry: TimelineEntry): void {
    const tail = this.entries.at(-1);
    if (this.hasNewer || (tail !== undefined && tail.seq !== entry.seq - 1)) {
      this.hasNewer = true;
      return;
    }
    if (!this.followTail && (this.entries.length >= WINDOW_MAX_EVENTS || this.windowBytes + entry.bytes > WINDOW_MAX_BYTES)) {
      this.hasNewer = true;
      return;
    }
    this.entries = [...this.entries, entry];
    this.windowBytes += entry.bytes;
    this.trimWindow("start");
  }

  /** Evicts from `side` until the window fits both caps. */
  private trimWindow(side: "start" | "end"): void {
    let drop = 0;
    let bytes = this.windowBytes;
    const count = this.entries.length;
    while (count - drop > WINDOW_MAX_EVENTS || bytes > WINDOW_MAX_BYTES) {
      const victim = side === "start" ? this.entries[drop] : this.entries[count - 1 - drop];
      if (victim === undefined) break;
      bytes -= victim.bytes;
      drop += 1;
    }
    if (drop === 0) return;
    this.entries = side === "start" ? this.entries.slice(drop) : this.entries.slice(0, count - drop);
    this.windowBytes = bytes;
    if (side === "end") this.hasNewer = true;
  }

  /** Returns false when a version mismatch forced a snapshot reset. */
  private applyRedaction(event: RoomEvent): boolean {
    const target = event.payload["target_event_id"];
    const version = event.payload["redaction_version"];
    if (typeof target !== "string" || typeof version !== "number") return true;
    if (version > this.redactionVersion + 1) {
      this.resnapshot();
      return false;
    }
    this.redactionVersion = Math.max(this.redactionVersion, version);
    const index = this.entries.findIndex((entry) => entry.key === target);
    const victim = this.entries[index];
    if (victim?.type === "event") {
      const next = this.entries.slice();
      next[index] = { type: "tombstone", key: victim.key, seq: victim.seq, bytes: 64 };
      this.windowBytes += 64 - victim.bytes;
      this.entries = next;
    }
    return true;
  }

  private reconcileFromEvent(event: RoomEvent): void {
    if (event.client_msg_id != null) {
      const command = this.commands.get(event.client_msg_id);
      if (command !== undefined && command.status !== "synced") {
        this.commands.set(event.client_msg_id, { ...command, status: "synced", reason: null, seq: event.seq });
      }
    }
    if (FINALIZING_KINDS[event.kind] === true && event.source_run_id != null && event.source_turn_id != null) {
      this.finalize(turnKey(event.source_run_id, event.source_turn_id));
    }
    if (event.kind === "plan_updated") this.plan = event.payload;
    if (event.kind === "driver_changed") {
      const driverUser = event.payload["driver_user_id"];
      const revision = event.payload["driver_revision"];
      if ((typeof driverUser === "string" || driverUser === null) && typeof revision === "number") {
        const current = this.driver;
        const mode = event.payload["execution_mode"];
        const generation = event.payload["mode_generation"];
        this.adoptDriver({
          driver_user_id: driverUser,
          driver_revision: revision,
          execution_mode:
            mode === "co_working" || mode === "gdd_auto" || mode === "pr_review_auto"
              ? mode
              : (current?.execution_mode ?? "co_working"),
          mode_generation: typeof generation === "number" ? generation : (current?.mode_generation ?? 0),
        });
      }
    }
  }

  private adoptDriver(next: DriverState): void {
    const current = this.driver;
    if (
      current !== null &&
      (next.driver_revision < current.driver_revision ||
        (next.driver_revision === current.driver_revision && next.mode_generation <= current.mode_generation))
    ) {
      return;
    }
    this.driver = next;
  }

  private finalize(key: TurnKey): void {
    this.finalizedTurns.add(key);
    this.activeTurns.delete(key);
    this.hiddenBuffers.delete(key);
    this.dirtyStreams.delete(key);
    if (this.streamingBuffers.delete(key)) this.revision += 1;
  }

  private coalesceHidden(key: TurnKey, delta: TokenDelta): DeltaOutcome {
    if (this.needsSnapshotOnVisible) return "overflow";
    let buffer = this.hiddenBuffers.get(key);
    const visibleLast = this.streamingBuffers.get(key)?.lastChunkSeq ?? -1;
    if (buffer === undefined) {
      buffer = { chunks: [], bytes: 0, lastChunkSeq: visibleLast, runId: delta.run_id, turnId: delta.turn_id };
      this.hiddenBuffers.set(key, buffer);
    }
    if (delta.chunk_seq <= buffer.lastChunkSeq) return "duplicate";
    const bytes = utf8ByteLength(delta.text);
    if (buffer.bytes + bytes > HIDDEN_BUFFER_CAP_BYTES) {
      this.needsSnapshotOnVisible = true;
      this.hiddenBuffers.clear();
      return "overflow";
    }
    buffer.chunks.push(delta.text);
    buffer.bytes += bytes;
    buffer.lastChunkSeq = delta.chunk_seq;
    return "coalesced";
  }

  /** Total UTF-8 bytes currently held in hidden-tab coalescing buffers. */
  hiddenBufferedBytes(): number {
    let total = 0;
    for (const buffer of this.hiddenBuffers.values()) total += buffer.bytes;
    return total;
  }
}
