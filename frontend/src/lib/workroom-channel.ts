import { evaluateChunkTransition, HiddenBuffers, turnKey, type DeltaOutcome, type StreamBuffer, type TurnKey } from "./hidden-buffers.ts";
import { jsonByteSize, LruSet } from "./lru.ts";
import {
  applyApprovalStateEvent,
  isSwitchSettled,
  latestLocalSwitchId,
  switchProgressFromEvent,
  switchProgressFromProjection,
  upsertSwitchProgress,
  type FidelityReceiptView,
  type SwitchProgressEntry,
} from "./switch-receipt.ts";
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
  type LatestSwitchProjection,
  type PendingApprovalProjection,
  type RoomEvent,
  type RoomProjection,
  type RoomStateUpdated,
  type SequencedFrame,
  type TakeoverOutcome,
  type TokenDelta,
  type TurnRef,
  type TurnStarted,
  type WorktreeDiffProjection,
} from "./wire-schemas.ts";

export const OUT_OF_ORDER_CAP = 64;
export const GAP_TIMEOUT_MS = 250;
export const FINALIZED_TURNS_CAP = 2048;
export const WINDOW_MAX_EVENTS = 600;
export const WINDOW_MAX_BYTES = 8 * 1024 * 1024;
const JOIN_BUFFER_CAP = 1024;
/** Per-entry bookkeeping on top of the serialized size (entry object, keys, row model). */
const ENTRY_OVERHEAD_BYTES = 64;

export { turnKey, type DeltaOutcome, type StreamBuffer, type TurnKey };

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

export type { SwitchProgressEntry };

export interface ChannelHost {
  /** Join (or rejoin) `workroom:<id>` with these parameters; the reply goes to `applyJoinReply`. */
  join(afterSeq: number, redactionVersion: number): void;
  armGapTimer(ms: number): void;
  cancelGapTimer(): void;
  /** `GET /api/v2/workrooms/:id/events?after_seq=&to_seq=`; the page goes to `applyCatchUp`. */
  fetchGap(afterSeq: number, toSeq: number): void;
  /** `room:get_switch` exact durable readback for one tracked switch; the record goes to `applySwitchReadback`. */
  fetchSwitch(switchId: string): void;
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

type JoinBuffered =
  | { readonly t: "frame"; readonly frame: SequencedFrame }
  | { readonly t: "started"; readonly ref: TurnStarted }
  | { readonly t: "delta"; readonly delta: TokenDelta }
  | { readonly t: "ended"; readonly ref: TurnRef };

const isTombstone = (frame: SequencedFrame): frame is Extract<SequencedFrame, { kind: "quarantined_tombstone" }> =>
  frame.kind === "quarantined_tombstone";

const FINALIZING_KINDS: Partial<Record<RoomEvent["kind"], true>> = { message: true, held_draft: true, switch_receipt: true };

function toEntry(frame: SequencedFrame): TimelineEntry {
  const bytes = ENTRY_OVERHEAD_BYTES + jsonByteSize(frame);
  if (isTombstone(frame)) return { type: "tombstone", key: frame.redacted_event_id, seq: frame.seq, bytes };
  return { type: "event", key: frame.id, seq: frame.seq, event: frame, bytes };
}

function parseReportedAtMs(diff: WorktreeDiffProjection | null | undefined): number | null {
  if (diff?.reported_at == null || diff.reported_at === "") return null;
  const ms = Date.parse(diff.reported_at);
  return Number.isFinite(ms) ? ms : null;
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
  /** Bounded viewport-independent switch progress map keyed by `switch_id` (R4-P3-01, immutable reference per update). */
  switchProgress: ReadonlyMap<string, SwitchProgressEntry> = new Map();
  /**
   * Local switch IDs not yet settled (aborted or resume proof known), read back exactly after every join
   * (P1-05). Tracked apart from the bounded `switchProgress` ring so eviction never re-reads settled ones (R4-P3-01).
   */
  readonly pendingSwitchIds = new Set<string>();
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
  private readonly hiddenBuffers = new HiddenBuffers();
  private readonly dirtyStreams = new Set<TurnKey>();
  /** Per-field sequence/version fences for cross-stream ordering (P2-02). */
  private planSeq = 0;
  private approvalsSeq = 0;
  private diffReportedAtMs: number | null = null;
  /** Projection version of the installed Diff; reset per join so only this join's live updates can outrank it. */
  private diffVersion = 0;
  private readonly liveStartedTurns = new Map<TurnKey, number | null>();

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
    // P1-05: A newer handoff can replace `latest_switch` and push a tracked switch's receipts out
    // of `recent_events`; read each unsettled local switch back exactly by `switch_id`.
    for (const switchId of this.pendingSwitchIds) this.host.fetchSwitch(switchId);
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

  receiveTurnStarted(ref: TurnStarted): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "started", ref });
      return;
    }
    const key = turnKey(ref.run_id, ref.turn_id);
    if (this.finalizedTurns.has(key) || this.activeTurns.has(key)) return;
    // P2-02: A start observed before the authoritative join/state baseline cannot reopen the turn.
    if (ref.projection_version !== undefined && ref.projection_version < this.projectionVersion) return;
    this.activeTurns.add(key);
    this.liveStartedTurns.set(key, ref.projection_version ?? null);
    this.revision += 1;
  }

  receiveTurnEnded(ref: TurnRef): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "ended", ref });
      return;
    }
    this.finalize(turnKey(ref.run_id, ref.turn_id));
  }

  /** Live `room:diff_updated`; a versioned update is ordered against join and state Diffs by `projection_version`. */
  receiveDiffUpdated(next: WorktreeDiffProjection, projectionVersion?: number): void {
    if (projectionVersion !== undefined) {
      if (projectionVersion < this.diffVersion) return;
      this.diffVersion = projectionVersion;
    }
    if (this.adoptDiff(next, projectionVersion !== undefined)) this.revision += 1;
  }

  /**
   * Applies authoritative live `room:state_updated` broadcasts (P1-05, P2-02, P2-03),
   * enforcing BOTH `projection_version` monotonicity AND cross-stream fences (`cut_seq`
   * against sequenced Plan/approvals events, `reported_at` against `room:diff_updated`,
   * and `projection_version` against live `run:turn_started` announcements).
   */
  receiveRoomStateUpdated(update: RoomStateUpdated): void {
    if (update.projection_version !== undefined) {
      if (update.projection_version < this.projectionVersion) return;
      this.projectionVersion = update.projection_version;
    }
    const stateCutSeq = update.cut_seq;
    const stateVersion = update.projection_version ?? null;
    const canApplyPlan =
      stateCutSeq === undefined
        ? this.planSeq === 0
        : stateCutSeq >= this.planSeq && stateCutSeq >= this.contiguousSeq;
    const canApplyApprovals =
      stateCutSeq === undefined
        ? this.approvalsSeq === 0
        : stateCutSeq >= this.approvalsSeq && stateCutSeq >= this.contiguousSeq;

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
    if ("plan" in update && update.plan !== undefined && canApplyPlan) {
      this.plan = update.plan;
      if (stateCutSeq !== undefined) this.planSeq = Math.max(this.planSeq, stateCutSeq);
    }
    if ("diff" in update && update.diff !== undefined) {
      // P2-02: An older full state (including `diff: null`) never replaces a newer live Diff.
      if (stateVersion === null) this.adoptDiff(update.diff ?? null, false);
      else if (stateVersion >= this.diffVersion) {
        this.diffVersion = stateVersion;
        this.adoptDiff(update.diff ?? null, true);
      }
    }
    if (update.pending_approvals !== undefined && canApplyApprovals) {
      this.pendingApprovals = update.pending_approvals;
      this.pendingApprovalsLoaded = true;
      if (stateCutSeq !== undefined) this.approvalsSeq = Math.max(this.approvalsSeq, stateCutSeq);
    }
    if (update.latest_switch !== undefined && update.latest_switch !== null) {
      this.reconcileLatestSwitch(update.latest_switch);
    }
    if (update.active_turns !== undefined) {
      this.reconcileActiveTurns(update.active_turns, stateVersion, false);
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
    const inc = delta.producer_incarnation ?? 0;
    if (delta.invalidated === true) {
      const currentInc = Math.max(this.streamingBuffers.get(key)?.incarnation ?? 0, this.hiddenBuffers.incarnationOf(key));
      if (inc > 0 && currentInc > 0 && inc < currentInc) return "duplicate";
      const hadVisible = this.streamingBuffers.delete(key);
      this.hiddenBuffers.drop(key);
      this.dirtyStreams.delete(key);
      const wasActive = this.activeTurns.delete(key);
      if (hadVisible || wasActive) this.revision += 1;
      return "invalidated";
    }
    if (this.finalizedTurns.has(key)) return "finalized";
    if (!this.activeTurns.has(key)) return "inactive";
    if (this.hidden) {
      if (this.needsSnapshotOnVisible) return "overflow";
      const outcome = this.hiddenBuffers.coalesce(key, delta, this.streamingBuffers.get(key));
      if (outcome === "overflow") this.needsSnapshotOnVisible = true;
      return outcome;
    }
    const buffer = this.streamingBuffers.get(key);
    const transition = evaluateChunkTransition(delta, buffer?.lastChunkSeq ?? 0, buffer?.incarnation ?? 0, buffer?.incomplete === true);
    if (transition.action === "duplicate") return "duplicate";
    if (transition.action === "gap") {
      this.markIncomplete(key, delta.run_id, delta.turn_id);
      return "gap";
    }
    this.writeStreamText(key, delta.run_id, delta.turn_id, delta.text, delta.chunk_seq, transition.nextInc, transition.reset);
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
    const buffers = this.hiddenBuffers.take();
    if (overflowed) {
      this.resnapshot();
      return;
    }
    for (const [key, hiddenBuffer] of buffers) {
      if (!this.activeTurns.has(key) || this.finalizedTurns.has(key)) continue;
      const shouldWrite =
        hiddenBuffer.reset ||
        hiddenBuffer.chunks.length > 0 ||
        hiddenBuffer.lastChunkSeq > (this.streamingBuffers.get(key)?.lastChunkSeq ?? 0);
      if (shouldWrite) {
        this.writeStreamText(
          key,
          hiddenBuffer.runId,
          hiddenBuffer.turnId,
          hiddenBuffer.chunks.join(""),
          hiddenBuffer.lastChunkSeq,
          hiddenBuffer.incarnation,
          hiddenBuffer.reset,
        );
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
    if (entry.kind === "switch_agent" && switchId !== null) {
      if (entry.switchId !== switchId) {
        const progress = this.switchProgress.get(switchId);
        if (!isSwitchSettled(progress)) this.pendingSwitchIds.add(switchId);
        if (progress === undefined) this.recordSwitchProgress({ switchId, status: "initiated", seq: receipt.seq ?? entry.seq });
      }
      // P1-05: A replayed receipt (same-id retry after a lost ACK) may hide progress made meanwhile.
      if (receipt.replayed === true && this.pendingSwitchIds.has(switchId)) this.host.fetchSwitch(switchId);
    }
    if (receipt.driver !== undefined) this.adoptDriver(receipt.driver);
    this.revision += 1;
  }

  /** Exact durable record for a tracked switch (`room:get_switch`); never regresses a newer status. */
  applySwitchReadback(record: LatestSwitchProjection): void {
    const before = this.switchProgress;
    this.recordSwitchProgress(switchProgressFromProjection(record));
    if (this.switchProgress !== before) this.revision += 1;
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
    this.diffVersion = 0;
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
    // P1-05: Reset the projection baseline cleanly to the newly joined server's
    // authoritative projection_version (never retaining a stale pre-restart high-water mark).
    this.projectionVersion = snapshot.projection_version ?? 0;
    this.planSeq = S;
    this.approvalsSeq = S;
    this.driver = snapshot.driver;
    this.plan = snapshot.plan;
    this.worktreeClaim = snapshot.worktree_claim;
    this.adoptJoinDiff(snapshot.diff ?? null, snapshot.projection_version);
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
    if (snapshot.latest_switch != null) {
      this.reconcileLatestSwitch(snapshot.latest_switch);
    }
    for (const entry of this.entries) {
      if (entry.type === "event") this.reconcileFromEvent(entry.event);
    }
    this.reconcileActiveTurns(snapshot.active_turns, snapshot.projection_version ?? null, true);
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
    // (even when `events` is empty!), resetting projectionVersion to the newly joined
    // server's authoritative baseline so a Control restart cannot strand the client.
    if (delta.projection !== undefined) {
      this.applyJoinRoomProjection(delta.projection, delta.cut_seq);
    } else {
      this.projectionVersion = 0;
    }
    this.reconcileActiveTurns(delta.active_turns, delta.projection?.projection_version ?? null, true);
    this.revision += 1;
    return true;
  }

  private applyJoinRoomProjection(projection: RoomProjection, cutSeq: number): void {
    this.projectionVersion = projection.projection_version;
    this.worktreeClaim = projection.worktree_claim ?? null;
    this.activeRuns = projection.active_runs;
    this.activeRunsLoaded = true;
    this.gddStage = projection.gdd_stage ?? null;
    this.plan = projection.plan;
    this.planSeq = Math.max(this.planSeq, cutSeq);
    if ("diff" in projection) {
      this.adoptJoinDiff(projection.diff ?? null, projection.projection_version);
    }
    this.pendingApprovals = projection.pending_approvals;
    this.pendingApprovalsLoaded = true;
    this.approvalsSeq = Math.max(this.approvalsSeq, cutSeq);
    if (projection.latest_switch != null) {
      this.reconcileLatestSwitch(projection.latest_switch);
    }
  }

  private reconcileActiveTurns(active: readonly TurnRef[], stateVersion: number | null, authoritativeJoin: boolean): void {
    const incoming = new Set<TurnKey>();
    for (const ref of active) {
      const key = turnKey(ref.run_id, ref.turn_id);
      if (!this.finalizedTurns.has(key)) incoming.add(key);
    }
    if (authoritativeJoin) {
      this.liveStartedTurns.clear();
    } else {
      // P2-02: Never let a stale `room:state_updated` erase a turn already announced
      // by a live `run:turn_started` until a strictly newer projection confirms its absence.
      for (const [key, startedVersion] of this.liveStartedTurns) {
        if (incoming.has(key) || this.finalizedTurns.has(key)) continue;
        if (startedVersion === null || stateVersion === null || stateVersion <= startedVersion) {
          incoming.add(key);
        } else {
          this.liveStartedTurns.delete(key);
        }
      }
    }
    this.activeTurns.clear();
    for (const key of incoming) this.activeTurns.add(key);
    for (const key of this.streamingBuffers.keys()) {
      if (!this.activeTurns.has(key)) {
        this.streamingBuffers.delete(key);
        this.dirtyStreams.delete(key);
      }
    }
    for (const key of this.hiddenBuffers.keys()) {
      if (!this.activeTurns.has(key)) this.hiddenBuffers.drop(key);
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
    const eventSwitchId = typeof event.payload["switch_id"] === "string" ? event.payload["switch_id"] : null;
    if (event.client_msg_id != null) {
      const command = this.commands.get(event.client_msg_id);
      if (command !== undefined && (command.status !== "synced" || (command.switchId == null && eventSwitchId !== null))) {
        this.commands.set(event.client_msg_id, {
          ...command,
          status: "synced",
          reason: null,
          seq: event.seq,
          switchId: command.switchId ?? eventSwitchId,
        });
      }
    }
    if (FINALIZING_KINDS[event.kind] === true && event.source_run_id != null && event.source_turn_id != null) {
      this.finalize(turnKey(event.source_run_id, event.source_turn_id));
    }
    if (event.kind === "plan_updated" && event.seq >= this.planSeq) {
      this.plan = event.payload;
      this.planSeq = event.seq;
    }
    this.reconcileSwitchEvent(event);
    if (event.kind === "approval_state" && event.seq >= this.approvalsSeq) {
      this.pendingApprovalsLoaded = true;
      this.approvalsSeq = event.seq;
      this.pendingApprovals = applyApprovalStateEvent(this.pendingApprovals, event);
    }
    const driver = driverOf(event, this.driver?.execution_mode ?? "interactive");
    if (driver !== null) this.adoptDriver(driver);
  }

  private adoptDiff(next: WorktreeDiffProjection | null, force: boolean): boolean {
    const nextMs = parseReportedAtMs(next);
    if (!force && next !== null && this.diff !== null && this.diffReportedAtMs !== null && nextMs !== null && nextMs < this.diffReportedAtMs) {
      return false;
    }
    this.diff = next;
    this.diffReportedAtMs = next === null ? null : (nextMs ?? (force ? null : this.diffReportedAtMs));
    return true;
  }

  /** A join's Diff installs unless a live `room:diff_updated` received during this join is newer (P2-02). */
  private adoptJoinDiff(next: WorktreeDiffProjection | null, projectionVersion: number | undefined): void {
    if (projectionVersion !== undefined && projectionVersion < this.diffVersion) return;
    this.diffVersion = projectionVersion ?? 0;
    this.adoptDiff(next, true);
  }

  private recordSwitchProgress(entry: SwitchProgressEntry): void {
    const latest = latestLocalSwitchId(this.commands.values());
    this.switchProgress = upsertSwitchProgress(this.switchProgress, entry, (id) => id === latest || this.pendingSwitchIds.has(id));
    if (isSwitchSettled(this.switchProgress.get(entry.switchId))) this.pendingSwitchIds.delete(entry.switchId);
  }

  private reconcileLatestSwitch(latest: LatestSwitchProjection): void {
    const entry = switchProgressFromProjection(latest);
    if (entry.receipt != null) this.latestSwitchReceipt = entry.receipt;
    this.recordSwitchProgress(entry);
  }

  private reconcileSwitchEvent(event: RoomEvent): void {
    const { entry, latestReceipt } = switchProgressFromEvent(event);
    if (latestReceipt !== null) this.latestSwitchReceipt = latestReceipt;
    if (entry !== null) this.recordSwitchProgress(entry);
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
    this.liveStartedTurns.delete(key);
    const wasActive = this.activeTurns.delete(key);
    this.hiddenBuffers.drop(key);
    this.dirtyStreams.delete(key);
    const hadStream = this.streamingBuffers.delete(key);
    // P2-03: Bump revision even when no streaming buffer existed (silent NO_REPLY completion)
    // so the store updates `activeTurnCount` and the Composer drains queued steers immediately!
    if (hadStream || wasActive) this.revision += 1;
  }

  private streamBuffer(key: TurnKey, runId: string, turnId: string): StreamBuffer {
    let buffer = this.streamingBuffers.get(key);
    if (buffer === undefined) {
      buffer = { key, runId, turnId, text: "", lastChunkSeq: 0, incarnation: 0, incomplete: false };
      this.streamingBuffers.set(key, buffer);
      this.revision += 1;
    }
    return buffer;
  }

  private writeStreamText(key: TurnKey, runId: string, turnId: string, text: string, chunkSeq: number, incarnation: number, reset: boolean): void {
    const buffer = this.streamBuffer(key, runId, turnId);
    if (reset) {
      const wasIncomplete = buffer.incomplete;
      buffer.text = text;
      buffer.incarnation = incarnation;
      buffer.incomplete = false;
      if (wasIncomplete) this.revision += 1;
    } else {
      buffer.text += text;
      if (incarnation > buffer.incarnation) buffer.incarnation = incarnation;
    }
    buffer.lastChunkSeq = chunkSeq;
    this.dirtyStreams.add(key);
  }
  private markIncomplete(key: TurnKey, runId: string, turnId: string): void {
    const buffer = this.streamBuffer(key, runId, turnId);
    if (buffer.incomplete) return;
    buffer.incomplete = true;
    this.revision += 1;
  }

  /** Total UTF-8 bytes currently held in hidden-tab coalescing buffers. */
  hiddenBufferedBytes(): number {
    return this.hiddenBuffers.bytes;
  }

  /** Total chunks currently held in hidden-tab coalescing buffers. */
  hiddenBufferedChunks(): number {
    return this.hiddenBuffers.chunks;
  }
}
