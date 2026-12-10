import { jsonByteSize, LruSet, utf8ByteLength } from "./lru.ts";
import { extractFidelityReceipt, type FidelityReceiptView } from "./switch-receipt.ts";
import {
  driverOf,
  redactionOf,
  type ActiveRunProjection,
  type CommandReceipt,
  type CommandRejection,
  type DriverState,
  type EventsPage,
  type GddStageProjection,
  type JoinDelta,
  type JoinReply,
  type JoinSnapshot,
  type PendingApprovalProjection,
  type RoomEvent,
  type RoomProjection,
  type RoomStateUpdated,
  type SequencedFrame,
  type TakeoverOutcome,
  type TokenDelta,
  type TurnRef,
  type WorktreeDiffProjection,
} from "./wire-schemas.ts";

export const OUT_OF_ORDER_CAP = 64;
export const GAP_TIMEOUT_MS = 250;
export const FINALIZED_TURNS_CAP = 2048;
/** Aggregate bytes and chunks held for all turns while the tab is hidden. */
export const HIDDEN_BUFFER_CAP_BYTES = 256 * 1024;
export const HIDDEN_BUFFER_MAX_CHUNKS = 4096;
export const WINDOW_MAX_EVENTS = 600;
export const WINDOW_MAX_BYTES = 8 * 1024 * 1024;
const JOIN_BUFFER_CAP = 1024;
/** Per-entry bookkeeping on top of the serialized size (entry object, keys, row model). */
const ENTRY_OVERHEAD_BYTES = 64;

export type TurnKey = string;
export const turnKey = (runId: string, turnId: string): TurnKey => `${runId}:${turnId}`;

export type TimelineEntry =
  | { readonly type: "event"; readonly key: string; readonly seq: number; readonly event: RoomEvent; readonly bytes: number }
  | { readonly type: "tombstone"; readonly key: string; readonly seq: number; readonly bytes: number };

export type CommandKind = "post_message" | "take_driver" | "pause_takeover" | "approve_tool" | "switch_agent" | "update_plan_item";
/** `unknown`: the push timed out, so whether Control applied it is unknown until a retry reads it back. */
export type CommandStatus = "pending" | "unknown" | "synced" | "rejected";

export interface CommandEntry {
  readonly clientMsgId: string;
  readonly kind: CommandKind;
  /** The exact payload sent; a retry resends it under the same `clientMsgId`. */
  readonly payload: Readonly<Record<string, unknown>>;
  readonly body: string | null;
  readonly status: CommandStatus;
  readonly reason: CommandRejection["error"] | null;
  /** Mode 3 external-effect outcome reported with a takeover receipt. */
  readonly outcome: TakeoverOutcome | null;
  readonly seq: number | null;
  /** Authoritative `switch_id` returned when Control accepts `switch_agent` (P1-05). */
  readonly switchId?: string | null | undefined;
}

/** Viewport-independent switch progress state tracked by `switch_id` before window trimming (P1-05). */
export interface SwitchProgressEntry {
  readonly switchId: string;
  readonly status: "initiated" | "completed" | "resumed" | "aborted";
  readonly receipt?: FidelityReceiptView | null | undefined;
  readonly error?: string | null | undefined;
  readonly seq?: number | null | undefined;
}

export interface StreamBuffer {
  readonly key: TurnKey;
  readonly runId: string;
  readonly turnId: string;
  text: string;
  lastChunkSeq: number;
  /** A chunk was lost; the text stops at the gap until the turn's final room event replaces it. */
  incomplete: boolean;
}

export interface ChannelHost {
  /** Join (or rejoin) `workroom:<id>` with these parameters; the reply goes to `applyJoinReply`. */
  join(afterSeq: number, redactionVersion: number): void;
  armGapTimer(ms: number): void;
  cancelGapTimer(): void;
  /** `GET /api/v2/workrooms/:id/events?after_seq=&to_seq=`; the page goes to `applyCatchUp`. */
  fetchGap(afterSeq: number, toSeq: number): void;
}

/** Identifies the join, window and redaction state a history request was issued against. */
export interface HistoryTicket {
  readonly joinEpoch: number;
  readonly generation: number;
  readonly redactionVersion: number;
}

/**
 * `stale`: the window the page was requested for is gone. `refetch`: the page cannot be trusted under the
 * current join or redaction state (a rejoin, a redaction in flight, or a server read older than the client's
 * redaction version), so its payloads may predate a quarantine; request it again.
 */
export type HistoryOutcome = "applied" | "ignored" | "stale" | "refetch";

export type DeltaOutcome = "applied" | "coalesced" | "duplicate" | "inactive" | "finalized" | "overflow" | "buffered" | "gap";

type JoinBuffered =
  | { readonly t: "frame"; readonly frame: SequencedFrame }
  | { readonly t: "started"; readonly ref: TurnRef }
  | { readonly t: "delta"; readonly delta: TokenDelta }
  | { readonly t: "ended"; readonly ref: TurnRef };

interface HiddenBuffer {
  readonly chunks: string[];
  bytes: number;
  lastChunkSeq: number;
  incomplete: boolean;
  readonly runId: string;
  readonly turnId: string;
}

const isTombstone = (frame: SequencedFrame): frame is Extract<SequencedFrame, { kind: "quarantined_tombstone" }> =>
  frame.kind === "quarantined_tombstone";

const FINALIZING_KINDS: Partial<Record<RoomEvent["kind"], true>> = { message: true, held_draft: true, switch_receipt: true };

function toEntry(frame: SequencedFrame): TimelineEntry {
  const bytes = ENTRY_OVERHEAD_BYTES + jsonByteSize(frame);
  if (isTombstone(frame)) return { type: "tombstone", key: frame.redacted_event_id, seq: frame.seq, bytes };
  return { type: "event", key: frame.id, seq: frame.seq, event: frame, bytes };
}

/** The frames `keep` selects, ascending; null when they do not form one contiguous run. */
function contiguousRun(frames: readonly SequencedFrame[], keep: (frame: SequencedFrame) => boolean): SequencedFrame[] | null {
  const run = frames.filter(keep).toSorted((a, b) => a.seq - b.seq);
  for (let i = 1; i < run.length; i += 1) if (run[i]?.seq !== (run[i - 1]?.seq ?? 0) + 1) return null;
  return run;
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
  /** Authoritative daemon-reported worktree diff projection (snapshot + `room:diff_updated`). */
  diff: WorktreeDiffProjection | null = null;
  /** Authoritative GDD stage projection including frozen `subject_commit_oid` and stage state. */
  gddStage: GddStageProjection | null = null;
  /** Authoritative active runs (`writer` vs `readonly` access modes). */
  activeRuns: readonly ActiveRunProjection[] = [];
  /** True once authoritative `active_runs` has been loaded from snapshot or live `room:state_updated`. */
  activeRunsLoaded = false;
  /** Authoritative pending native tool approvals in this workroom. */
  pendingApprovals: readonly PendingApprovalProjection[] = [];
  /** True once authoritative `pending_approvals` has been loaded from snapshot or live `approval_state`. */
  pendingApprovalsLoaded = false;
  /** Monotonic projection version accepted from cold/warm join or live `room:state_updated` (P1-05, P2-02). */
  projectionVersion = 0;
  /** Viewport-independent switch progress map keyed by `switch_id` (updated BEFORE history window trimming, P1-05). */
  readonly switchProgress = new Map<string, SwitchProgressEntry>();
  /** Latest switch receipt seen across the room regardless of viewport trimming. */
  latestSwitchReceipt: FidelityReceiptView | null = null;
  /** Timeline window, ascending by seq (<= WINDOW_MAX_EVENTS and <= WINDOW_MAX_BYTES). */
  entries: TimelineEntry[] = [];
  windowBytes = 0;
  /** Bumped whenever the window is replaced (snapshot or jump); history pages for an older window are stale. */
  windowGeneration = 0;
  /** Bumped by every join that goes live (cold or warm); history requested under another join is refetched. */
  joinEpoch = 0;
  /**
   * Highest redaction version an accepted history page was read under. It can run ahead of the sequenced
   * `redactionVersion` (never the join cursor): once such a page may show a quarantine, an older read cannot undo it.
   */
  historyReadVersion = 0;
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
  private hiddenBytes = 0;
  private hiddenChunks = 0;
  private readonly dirtyStreams = new Set<TurnKey>();

  constructor(private readonly host: ChannelHost) {}

  /** Connects or reconnects; reconnects always resume from `contiguousSeq`. */
  connect(): void {
    this.startJoin(this.contiguousSeq);
  }

  /** The transport dropped: stop accepting frames until the next `connect()` replays from `contiguousSeq`. */
  connectionLost(): void {
    this.phase = "idle";
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    this.clearGapState();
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
    this.joinEpoch += 1;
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
    // A snapshot is already due on visibility: further frames are speculative.
    if (this.hidden && this.needsSnapshotOnVisible) return;
    if (frame.seq === this.contiguousSeq + 1) {
      this.applySequenced(frame);
      this.drainPending();
      return;
    }
    if (this.hidden) {
      this.markHiddenGap();
      return;
    }
    // A new key at capacity resets instead of inserting: the map never holds more than the cap.
    if (!this.pendingOutOfOrder.has(frame.seq) && this.pendingOutOfOrder.size >= OUT_OF_ORDER_CAP) {
      this.resnapshot();
      return;
    }
    this.pendingOutOfOrder.set(frame.seq, frame);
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

  receiveDiffUpdated(next: WorktreeDiffProjection): void {
    this.diff = next;
    this.revision += 1;
  }

  /**
   * Applies authoritative live `room:state_updated` broadcasts (P1-05, P2-02, P2-03),
   * rejecting out-of-order stale frames whose `projection_version` is older than the
   * already-applied authoritative projection!
   */
  receiveRoomStateUpdated(update: RoomStateUpdated): void {
    if (update.projection_version !== undefined) {
      if (update.projection_version < this.projectionVersion) return;
      this.projectionVersion = update.projection_version;
    }
    if ("worktree_claim" in update) {
      this.worktreeClaim = update.worktree_claim ?? null;
    }
    if (update.active_runs !== undefined) {
      this.activeRuns = update.active_runs;
      this.activeRunsLoaded = true;
    }
    if ("gdd_stage" in update) {
      this.gddStage = update.gdd_stage ?? null;
    }
    if ("plan" in update && update.plan !== undefined) {
      this.plan = update.plan;
    }
    if ("diff" in update && update.diff !== undefined) {
      this.diff = update.diff ?? null;
    }
    if (update.pending_approvals !== undefined) {
      this.pendingApprovals = update.pending_approvals;
      this.pendingApprovalsLoaded = true;
    }
    if (update.active_turns !== undefined) {
      this.reconcileActiveTurns(update.active_turns);
    }
    this.revision += 1;
  }

  /** Admits only the next `chunk_seq` of an active turn; a forward jump marks the stream incomplete. */
  receiveTokenDelta(delta: TokenDelta): DeltaOutcome {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "delta", delta });
      return "buffered";
    }
    const key = turnKey(delta.run_id, delta.turn_id);
    if (this.finalizedTurns.has(key)) return "finalized";
    if (!this.activeTurns.has(key)) return "inactive";
    if (this.hidden) return this.coalesceHidden(key, delta);
    const buffer = this.streamingBuffers.get(key);
    const last = buffer?.lastChunkSeq ?? 0;
    if (delta.chunk_seq <= last) return "duplicate";
    if (buffer?.incomplete === true) return "gap";
    if (delta.chunk_seq !== last + 1) {
      this.markIncomplete(key, delta.run_id, delta.turn_id);
      return "gap";
    }
    this.appendStreamText(key, delta.run_id, delta.turn_id, delta.text, delta.chunk_seq);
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
      if (this.gapTimerArmed) this.markHiddenGap();
      return;
    }
    const overflowed = this.needsSnapshotOnVisible;
    this.needsSnapshotOnVisible = false;
    const buffers = [...this.hiddenBuffers.entries()];
    this.clearHiddenBuffers();
    if (overflowed) {
      this.resnapshot();
      return;
    }
    for (const [key, hiddenBuffer] of buffers) {
      if (!this.activeTurns.has(key) || this.finalizedTurns.has(key)) continue;
      if (hiddenBuffer.chunks.length > 0 || hiddenBuffer.lastChunkSeq > (this.streamingBuffers.get(key)?.lastChunkSeq ?? 0)) {
        this.appendStreamText(key, hiddenBuffer.runId, hiddenBuffer.turnId, hiddenBuffer.chunks.join(""), hiddenBuffer.lastChunkSeq);
      }
      if (hiddenBuffer.incomplete) this.markIncomplete(key, hiddenBuffer.runId, hiddenBuffer.turnId);
    }
  }

  /**
   * Registers an optimistic command. A repeated `clientMsgId` returns the original entry; retrying an
   * `unknown` (timed-out) command returns it to `pending` with its original payload.
   */
  beginCommand(kind: CommandKind, clientMsgId: string, payload: Readonly<Record<string, unknown>> = {}): CommandEntry {
    const existing = this.commands.get(clientMsgId);
    if (existing !== undefined) {
      if (existing.status !== "unknown") return existing;
      const retried: CommandEntry = { ...existing, status: "pending" };
      this.commands.set(clientMsgId, retried);
      this.revision += 1;
      return retried;
    }
    const body = typeof payload["body"] === "string" ? payload["body"] : null;
    const entry: CommandEntry = { clientMsgId, kind, payload, body, status: "pending", reason: null, outcome: null, seq: null, switchId: null };
    this.commands.set(clientMsgId, entry);
    this.revision += 1;
    return entry;
  }

  /**
   * Re-registers a command sent by an earlier mount of this room whose receipt never arrived. Its outcome
   * is `unknown` until a replayed event carrying its id or a same-id retry reads it back.
   */
  restoreCommand(kind: CommandKind, clientMsgId: string, payload: Readonly<Record<string, unknown>>): void {
    if (this.commands.has(clientMsgId)) return;
    const body = typeof payload["body"] === "string" ? payload["body"] : null;
    this.commands.set(clientMsgId, { clientMsgId, kind, payload, body, status: "unknown", reason: null, outcome: null, seq: null, switchId: null });
    this.revision += 1;
  }

  /** No receipt arrived in time: the outcome is uncertain, never assumed applied or failed. */
  commandTimedOut(clientMsgId: string): void {
    const entry = this.commands.get(clientMsgId);
    if (entry?.status !== "pending") return;
    this.commands.set(clientMsgId, { ...entry, status: "unknown" });
    this.revision += 1;
  }

  commandAccepted(receipt: CommandReceipt): void {
    const entry = this.commands.get(receipt.client_msg_id);
    if (entry === undefined || entry.status === "rejected") return;
    const switchId = receipt.switch_id ?? entry.switchId ?? null;
    this.commands.set(receipt.client_msg_id, {
      ...entry,
      status: "synced",
      seq: receipt.seq ?? entry.seq,
      outcome: receipt.intent_outcome ?? entry.outcome,
      switchId,
    });
    if (entry.kind === "switch_agent" && switchId !== null && !this.switchProgress.has(switchId)) {
      this.switchProgress.set(switchId, {
        switchId,
        status: "initiated",
        seq: receipt.seq ?? entry.seq,
      });
    }
    if (receipt.driver !== undefined) this.adoptDriver(receipt.driver);
    this.revision += 1;
  }

  commandRejected(rejection: CommandRejection): void {
    const entry = this.commands.get(rejection.client_msg_id);
    if (entry?.status !== "pending" && entry?.status !== "unknown") return;
    this.commands.set(rejection.client_msg_id, { ...entry, status: "rejected", reason: rejection.error });
    this.revision += 1;
  }

  /** Captures the join/window/redaction state a history request is issued against. */
  historyTicket(): HistoryTicket {
    return { joinEpoch: this.joinEpoch, generation: this.windowGeneration, redactionVersion: this.redactionVersion };
  }

  /** Older history page ending right before the window start. */
  prependHistory(page: EventsPage, ticket: HistoryTicket): HistoryOutcome {
    const blocked = this.ticketOutcome(page, ticket);
    if (blocked !== null) return blocked;
    const first = this.entries[0];
    if (first === undefined) return "ignored";
    const older = contiguousRun(page.events, (frame) => frame.seq < first.seq);
    if (older?.at(-1)?.seq !== first.seq - 1) return "ignored";
    const added = older.map(toEntry);
    this.entries = [...added, ...this.entries];
    for (const entry of added) this.windowBytes += entry.bytes;
    this.followTail = false;
    this.trimWindow("end");
    this.revision += 1;
    return "applied";
  }

  /** Newer history page starting right after the window end while `hasNewer`. */
  appendHistory(page: EventsPage, ticket: HistoryTicket): HistoryOutcome {
    const blocked = this.ticketOutcome(page, ticket);
    if (blocked !== null) return blocked;
    const last = this.entries.at(-1);
    if (last === undefined || !this.hasNewer) return "ignored";
    const newer = contiguousRun(page.events, (frame) => frame.seq > last.seq && frame.seq <= this.contiguousSeq);
    if (newer?.[0]?.seq !== last.seq + 1) return "ignored";
    const added = newer.map(toEntry);
    this.entries = [...this.entries, ...added];
    for (const entry of added) this.windowBytes += entry.bytes;
    const tail = this.entries.at(-1);
    this.hasNewer = tail !== undefined && tail.seq < this.contiguousSeq;
    this.trimWindow("start");
    this.revision += 1;
    return "applied";
  }

  /**
   * Replaces the window with one contiguous history slice (jump to the live tail, or restore a saved
   * reading position). A slice ending at `contiguousSeq` re-pins the window to the tail.
   */
  replaceWindow(page: EventsPage, ticket: HistoryTicket): HistoryOutcome {
    const blocked = this.ticketOutcome(page, ticket);
    if (blocked !== null) return blocked;
    const slice = contiguousRun(page.events, (frame) => frame.seq <= this.contiguousSeq);
    const last = slice?.at(-1);
    if (slice === null || last === undefined) return "ignored";
    this.entries = slice.map(toEntry);
    this.windowBytes = this.entries.reduce((sum, entry) => sum + entry.bytes, 0);
    this.hasNewer = last.seq < this.contiguousSeq;
    this.followTail = !this.hasNewer;
    this.trimWindow(this.followTail ? "start" : "end");
    this.windowGeneration += 1;
    this.revision += 1;
    return "applied";
  }

  setFollowTail(follow: boolean): void {
    this.followTail = follow;
  }

  private ticketOutcome(page: EventsPage, ticket: HistoryTicket): HistoryOutcome | null {
    if (this.phase !== "live" || ticket.generation !== this.windowGeneration) return "stale";
    const floor = Math.max(this.redactionVersion, this.historyReadVersion);
    const current = ticket.joinEpoch === this.joinEpoch && ticket.redactionVersion === this.redactionVersion && page.redaction_version >= floor;
    if (!current) return "refetch";
    this.historyReadVersion = page.redaction_version;
    return null;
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

  /** A hidden-tab gap is repaired by one snapshot on visibility; stop holding speculative frames now. */
  private markHiddenGap(): void {
    this.needsSnapshotOnVisible = true;
    this.clearGapState();
  }

  private applySnapshot(snapshot: JoinSnapshot): void {
    const S = snapshot.cut_seq;
    this.cutSeq = S;
    this.contiguousSeq = S;
    this.maxSeenSeq = S;
    this.redactionVersion = snapshot.redaction_version;
    if (snapshot.projection_version !== undefined) {
      this.projectionVersion = Math.max(this.projectionVersion, snapshot.projection_version);
    }
    this.driver = snapshot.driver;
    this.plan = snapshot.plan;
    this.worktreeClaim = snapshot.worktree_claim;
    this.diff = snapshot.diff ?? null;
    this.gddStage =
      snapshot.gdd_stage_detail ??
      (snapshot.gdd_stage === null
        ? null
        : { stage: snapshot.gdd_stage, state: "pending", mode_generation: snapshot.driver?.mode_generation ?? 1 });
    if (snapshot.active_runs !== undefined) {
      this.activeRuns = snapshot.active_runs;
      this.activeRunsLoaded = true;
    } else {
      this.activeRuns = [];
      this.activeRunsLoaded = false;
    }
    if (snapshot.pending_approvals !== undefined) {
      this.pendingApprovals = snapshot.pending_approvals;
      this.pendingApprovalsLoaded = true;
    } else {
      this.pendingApprovals = [];
      this.pendingApprovalsLoaded = false;
    }
    this.entries = snapshot.recent_events
      .filter((frame) => frame.seq <= S)
      .toSorted((a, b) => a.seq - b.seq)
      .map(toEntry);
    this.windowBytes = this.entries.reduce((sum, entry) => sum + entry.bytes, 0);
    this.windowGeneration += 1;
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
      // applySequenced can resnapshot; TS keeps the narrowed phase.
      // eslint-disable-next-line @typescript-eslint/no-unnecessary-condition
      if (this.phase !== "live") return false;
    }
    if (this.contiguousSeq !== delta.cut_seq || this.redactionVersion !== delta.redaction_version) {
      this.resnapshot();
      return false;
    }
    // P1-05 & P2-02: Apply authoritative room projection on warm delta reconnects
    // (even when `events` is empty!), fenced by monotonic `projection_version`.
    if (delta.projection !== undefined) {
      this.applyRoomProjection(delta.projection);
    }
    this.reconcileActiveTurns(delta.active_turns);
    this.revision += 1;
    return true;
  }

  private applyRoomProjection(projection: RoomProjection): void {
    if (projection.projection_version < this.projectionVersion) return;
    this.projectionVersion = projection.projection_version;
    this.worktreeClaim = projection.worktree_claim ?? null;
    this.activeRuns = projection.active_runs;
    this.activeRunsLoaded = true;
    this.gddStage = projection.gdd_stage ?? null;
    this.plan = projection.plan;
    if ("diff" in projection) {
      this.diff = projection.diff ?? null;
    }
    this.pendingApprovals = projection.pending_approvals;
    this.pendingApprovalsLoaded = true;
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
      if (!this.activeTurns.has(key)) this.dropHiddenBuffer(key);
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
    if (!isTombstone(frame) && frame.kind === "redaction_applied" && !this.applyRedaction(frame)) return;
    this.contiguousSeq = frame.seq;
    if (!isTombstone(frame)) this.reconcileFromEvent(frame);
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

  /** Evicts the target in place; false when a malformed or skipped version forced a snapshot reset. */
  private applyRedaction(event: RoomEvent): boolean {
    const redaction = redactionOf(event);
    if (redaction === null || redaction.redaction_version > this.redactionVersion + 1) {
      this.resnapshot();
      return false;
    }
    this.redactionVersion = Math.max(this.redactionVersion, redaction.redaction_version);
    const index = this.entries.findIndex((entry) => entry.key === redaction.target_event_id);
    const victim = this.entries[index];
    if (victim?.type === "event") {
      const next = this.entries.slice();
      const tombstone = toEntry({ seq: victim.seq, kind: "quarantined_tombstone", redacted_event_id: victim.key });
      next[index] = tombstone;
      this.windowBytes += tombstone.bytes - victim.bytes;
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
    this.reconcileSwitchEvent(event);
    if (event.kind === "approval_state") {
      this.pendingApprovalsLoaded = true;
      const aid =
        typeof event.payload["approval_request_id"] === "string"
          ? event.payload["approval_request_id"]
          : typeof event.payload["approval_id"] === "string"
            ? event.payload["approval_id"]
            : null;
      const status = typeof event.payload["status"] === "string" ? event.payload["status"] : null;
      if (aid !== null && status !== null) {
        if (status === "pending") {
          const runId = typeof event.payload["run_id"] === "string" ? event.payload["run_id"] : "";
          const turnId = typeof event.payload["turn_id"] === "string" ? event.payload["turn_id"] : "";
          const existingIdx = this.pendingApprovals.findIndex((a) => a.approval_id === aid);
          const nextItem: PendingApprovalProjection = {
            approval_id: aid,
            run_id: runId,
            turn_id: turnId,
            status: "pending",
            payload: event.payload,
            requested_at: event.occurred_at,
          };
          if (existingIdx === -1) {
            this.pendingApprovals = [...this.pendingApprovals, nextItem];
          } else {
            // Merge payload preview fields without dropping previously known tool preview keys.
            const prev = this.pendingApprovals[existingIdx];
            this.pendingApprovals = [
              ...this.pendingApprovals.slice(0, existingIdx),
              { ...nextItem, payload: { ...prev?.payload, ...event.payload } },
              ...this.pendingApprovals.slice(existingIdx + 1),
            ];
          }
        } else {
          this.pendingApprovals = this.pendingApprovals.filter((a) => a.approval_id !== aid);
        }
      }
    }
    const driver = driverOf(event, this.driver?.execution_mode ?? "co_working");
    if (driver !== null) this.adoptDriver(driver);
  }

  /**
   * P1-05: Track switch initiation, completion, resume, and abort strictly by `switch_id`
   * inside the channel reducer BEFORE viewport history-window trimming so detached history
   * reading NEVER drops or mis-correlates switch progress!
   */
  private reconcileSwitchEvent(event: RoomEvent): void {
    const switchId = typeof event.payload["switch_id"] === "string" ? event.payload["switch_id"] : null;
    if (event.kind === "switch_receipt") {
      const receipt = extractFidelityReceipt(event.payload);
      this.latestSwitchReceipt = receipt;
      if (switchId !== null) {
        const existing = this.switchProgress.get(switchId);
        if (existing?.seq != null && event.seq < existing.seq) return;
        this.switchProgress.set(switchId, {
          switchId,
          status: receipt.resumed === "pending" ? "completed" : "resumed",
          receipt,
          seq: event.seq,
        });
      }
      return;
    }
    if (event.kind === "system_notice" && switchId !== null) {
      const notice = event.payload["notice"];
      if (notice === "agent_switch_aborted") {
        const existing = this.switchProgress.get(switchId);
        if (existing?.seq != null && event.seq < existing.seq) return;
        const errText = typeof event.payload["error"] === "string" ? event.payload["error"] : null;
        this.switchProgress.set(switchId, {
          switchId,
          status: "aborted",
          error: errText,
          seq: event.seq,
        });
      } else if (notice === "agent_switch_initiated" && !this.switchProgress.has(switchId)) {
        this.switchProgress.set(switchId, {
          switchId,
          status: "initiated",
          seq: event.seq,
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
    const wasActive = this.activeTurns.delete(key);
    this.dropHiddenBuffer(key);
    this.dirtyStreams.delete(key);
    const hadStream = this.streamingBuffers.delete(key);
    // P2-03: Bump revision even when no streaming buffer existed (silent NO_REPLY completion)
    // so the store updates `activeTurnCount` and the Composer drains queued steers immediately!
    if (hadStream || wasActive) this.revision += 1;
  }

  private streamBuffer(key: TurnKey, runId: string, turnId: string): StreamBuffer {
    let buffer = this.streamingBuffers.get(key);
    if (buffer === undefined) {
      buffer = { key, runId, turnId, text: "", lastChunkSeq: 0, incomplete: false };
      this.streamingBuffers.set(key, buffer);
      this.revision += 1;
    }
    return buffer;
  }

  private appendStreamText(key: TurnKey, runId: string, turnId: string, text: string, chunkSeq: number): void {
    const buffer = this.streamBuffer(key, runId, turnId);
    buffer.text += text;
    buffer.lastChunkSeq = chunkSeq;
    this.dirtyStreams.add(key);
  }

  private markIncomplete(key: TurnKey, runId: string, turnId: string): void {
    const buffer = this.streamBuffer(key, runId, turnId);
    if (buffer.incomplete) return;
    buffer.incomplete = true;
    this.revision += 1;
  }

  private coalesceHidden(key: TurnKey, delta: TokenDelta): DeltaOutcome {
    if (this.needsSnapshotOnVisible) return "overflow";
    const visible = this.streamingBuffers.get(key);
    let buffer = this.hiddenBuffers.get(key);
    const last = buffer?.lastChunkSeq ?? visible?.lastChunkSeq ?? 0;
    if (delta.chunk_seq <= last) return "duplicate";
    if (visible?.incomplete === true || buffer?.incomplete === true) return "gap";
    if (buffer === undefined) {
      buffer = { chunks: [], bytes: 0, lastChunkSeq: last, incomplete: false, runId: delta.run_id, turnId: delta.turn_id };
      this.hiddenBuffers.set(key, buffer);
    }
    if (delta.chunk_seq !== last + 1) {
      buffer.incomplete = true;
      return "gap";
    }
    const bytes = utf8ByteLength(delta.text);
    if (bytes > 0) {
      if (this.hiddenBytes + bytes > HIDDEN_BUFFER_CAP_BYTES || this.hiddenChunks >= HIDDEN_BUFFER_MAX_CHUNKS) {
        this.needsSnapshotOnVisible = true;
        this.clearHiddenBuffers();
        return "overflow";
      }
      buffer.chunks.push(delta.text);
      buffer.bytes += bytes;
      this.hiddenBytes += bytes;
      this.hiddenChunks += 1;
    }
    buffer.lastChunkSeq = delta.chunk_seq;
    return "coalesced";
  }

  private dropHiddenBuffer(key: TurnKey): void {
    const buffer = this.hiddenBuffers.get(key);
    if (buffer === undefined) return;
    this.hiddenBuffers.delete(key);
    this.hiddenBytes -= buffer.bytes;
    this.hiddenChunks -= buffer.chunks.length;
  }

  private clearHiddenBuffers(): void {
    this.hiddenBuffers.clear();
    this.hiddenBytes = 0;
    this.hiddenChunks = 0;
  }

  /** Total UTF-8 bytes currently held in hidden-tab coalescing buffers. */
  hiddenBufferedBytes(): number {
    return this.hiddenBytes;
  }

  /** Total chunks currently held in hidden-tab coalescing buffers. */
  hiddenBufferedChunks(): number {
    return this.hiddenChunks;
  }
}
