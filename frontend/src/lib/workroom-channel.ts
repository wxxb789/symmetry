import {
  evaluateChunkTransition,
  HiddenBuffers,
  turnKey,
  type DeltaOutcome,
  type StreamBuffer,
  type TurnKey,
} from "./hidden-buffers.ts";
import { jsonByteSize, LruSet } from "./lru.ts";
import { applyApprovalStateEvent, switchProgressFromProjection, type FidelityReceiptView, type SwitchProgressEntry } from "./switch-receipt.ts";
import {
  driverOf,
  switchIdOf,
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
  type PlanItem,
  type QuarantinedTombstone,
  type RoomEvent,
  type RoomProjection,
  type RoomStateUpdated,
  type SequencedFrame,
  type TakeoverOutcome,
  type TokenDelta,
  type TurnRef,
  type TurnStarted,
  type WorktreeClaimProjection,
  type WorktreeDiffProjection,
} from "./wire-schemas.ts";

export const FINALIZED_TURNS_CAP = 2048;
export const WINDOW_MAX_EVENTS = 600;
export const WINDOW_MAX_BYTES = 8 * 1024 * 1024;
const JOIN_BUFFER_CAP = 1024;
/** Per-entry bookkeeping on top of the serialized size (entry object, keys, row model). */
const ENTRY_OVERHEAD_BYTES = 64;

export { turnKey, type DeltaOutcome, type StreamBuffer, type SwitchProgressEntry, type TurnKey };

export type TimelineEntry =
  | { readonly type: "event"; readonly key: string; readonly seq: number; readonly event: RoomEvent; readonly bytes: number }
  | { readonly type: "tombstone"; readonly key: string; readonly seq: number; readonly bytes: number };

export type CommandKind =
  | "post_message"
  | "take_driver"
  | "pause_takeover"
  | "approve_tool"
  | "switch_agent"
  | "update_plan_item"
  | "redact_event";
/** `unknown`: the request timed out or failed ambiguously, so whether Control applied it is unknown until retry readback. */
export type CommandStatus = "pending" | "unknown" | "synced" | "rejected";

export interface CommandEntry {
  readonly clientMsgId: string;
  readonly kind: CommandKind;
  /** The exact payload sent; a retry resends it under the same `clientMsgId`. */
  readonly payload: Readonly<Record<string, unknown>>;
  readonly body: string | null;
  readonly status: CommandStatus;
  readonly reason: CommandRejection["error"] | null;
  /** Mode 3 external-effect outcome reported with a takeover receipt when present. */
  readonly outcome: TakeoverOutcome | null;
  readonly seq: number | null;
  /** Authoritative `switch_id` returned when Control accepts `switch_agent`. */
  readonly switchId?: string | null | undefined;
}

export interface ChannelHost {
  /** Join (or rejoin) `workroom:<id>` with these parameters; the reply goes to `applyJoinReply`. */
  join(afterSeq: number, redactionVersion: number): void;
  /**
   * Requests one authoritative snapshot replacement over the channel (`pull_events` with
   * `after_seq: 0`); the `WorkroomJoinResponse` snapshot goes to `applyJoinReply`.
   */
  pullSnapshot(): void;
}

type JoinBuffered =
  | { readonly t: "frame"; readonly frame: SequencedFrame }
  | { readonly t: "started"; readonly ref: TurnStarted }
  | { readonly t: "delta"; readonly delta: TokenDelta }
  | { readonly t: "ended"; readonly ref: TurnRef }
  | { readonly t: "state"; readonly update: RoomStateUpdated };

const isTombstone = (frame: SequencedFrame): frame is QuarantinedTombstone => frame.kind === "quarantined_tombstone";

const FINALIZING_KINDS: Partial<Record<RoomEvent["kind"], true>> = { message: true, held_draft: true, switch_receipt: true };

function toEntry(frame: SequencedFrame): TimelineEntry {
  const bytes = ENTRY_OVERHEAD_BYTES + jsonByteSize(frame);
  if (isTombstone(frame)) return { type: "tombstone", key: frame.redacted_event_id, seq: frame.seq, bytes };
  return { type: "event", key: frame.id, seq: frame.seq, event: frame, bytes };
}

function contiguousAscending(frames: readonly SequencedFrame[], keep: (frame: SequencedFrame) => boolean): SequencedFrame[] | null {
  const run = frames.filter(keep).toSorted((a, b) => a.seq - b.seq);
  for (let i = 1; i < run.length; i += 1) {
    if (run[i]?.seq !== (run[i - 1]?.seq ?? 0) + 1) return null;
  }
  return run;
}

export class WorkroomChannel {
  phase: "idle" | "joining" | "live" = "idle";
  /** Highest contiguously applied room event sequence. */
  roomSeq = 0;
  /** Highest applied room projection state_version. */
  stateVersion = 0;
  /** Room quarantine counter; any change requires an authoritative replacement. */
  redactionVersion = 0;
  driver: DriverState | null = null;
  plan: readonly PlanItem[] = [];
  worktreeClaim: WorktreeClaimProjection | null = null;
  diff: WorktreeDiffProjection | null = null;
  gddStage: GddStageProjection | null = null;
  activeRuns: readonly ActiveRunProjection[] = [];
  activeRunsLoaded = false;
  pendingApprovals: readonly PendingApprovalProjection[] = [];
  pendingApprovalsLoaded = false;
  /** Latest switch projection derived strictly from snapshot / `room:state_updated` projection. */
  latestSwitch: LatestSwitchProjection | null = null;
  switchProgress: ReadonlyMap<string, SwitchProgressEntry> = new Map();
  latestSwitchReceipt: FidelityReceiptView | null = null;
  /** Timeline window, ascending by seq (<= WINDOW_MAX_EVENTS and <= WINDOW_MAX_BYTES). */
  entries: TimelineEntry[] = [];
  windowBytes = 0;
  hasNewer = false;
  followTail = true;
  readonly activeTurns = new Set<TurnKey>();
  readonly finalizedTurns = new LruSet<TurnKey>(FINALIZED_TURNS_CAP);
  readonly streamingBuffers = new Map<TurnKey, StreamBuffer>();
  readonly commands = new Map<string, CommandEntry>();
  hidden = false;
  needsSnapshotOnVisible = false;
  /** Bumped on every change to `entries`, `commands`, `driver`, projection or stream membership. */
  revision = 0;

  private joiningKind: "join" | "snapshot" | null = null;
  private resnapshotAfterJoin = false;
  private joinBuffer: JoinBuffered[] = [];
  private joinBufferOverflowed = false;
  private readonly hiddenBuffers = new HiddenBuffers();
  private readonly dirtyStreams = new Set<TurnKey>();
  /** Version of the live `run:turn_started` announcement, so an older room state cannot erase it. */
  private readonly liveStartedTurns = new Map<TurnKey, number | null>();

  constructor(private readonly host: ChannelHost) {}

  /** Connects or reconnects; reconnects resume from `roomSeq`. */
  connect(): void {
    if (this.phase === "joining") return;
    this.startJoin(this.roomSeq);
  }

  /** The transport dropped: stop accepting frames until the next `connect()` resumes from `roomSeq`. */
  connectionLost(): void {
    this.phase = "idle";
    this.joiningKind = null;
    this.resnapshotAfterJoin = false;
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
  }

  /** A frame failed validation/decoding: never guess its content; request one snapshot replacement. */
  receiveUndecodableFrame(): void {
    if (this.phase === "live") {
      this.resnapshot();
      return;
    }
    if (this.phase === "joining" && this.joiningKind === "join") this.resnapshotAfterJoin = true;
  }

  private isLive(): boolean {
    return this.phase === "live";
  }

  applyJoinReply(reply: JoinReply): void {
    if (this.phase !== "joining") return;
    const buffered = this.joinBuffer;
    const overflowed = this.joinBufferOverflowed;
    const afterJoinResnapshot = this.resnapshotAfterJoin;
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    this.resnapshotAfterJoin = false;
    this.joiningKind = null;
    this.phase = "live";
    if (reply.mode === "snapshot") {
      this.applySnapshot(reply);
    } else if (!this.applyDelta(reply)) {
      return;
    }
    if (!this.isLive()) return;
    if (overflowed || afterJoinResnapshot) {
      this.resnapshot();
      return;
    }
    for (const item of buffered) {
      if (!this.isLive()) break;
      if (item.t === "frame") this.receiveFrame(item.frame);
      else if (item.t === "started") this.receiveTurnStarted(item.ref);
      else if (item.t === "delta") this.receiveTokenDelta(item.delta);
      else if (item.t === "ended") this.receiveTurnEnded(item.ref);
      else this.receiveRoomStateUpdated(item.update);
    }
  }

  receiveFrame(frame: SequencedFrame): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "frame", frame });
      return;
    }
    if (this.phase !== "live") return;
    if (frame.seq <= this.roomSeq) return;
    if (frame.seq !== this.roomSeq + 1) {
      this.resnapshot();
      return;
    }
    this.applySequenced(frame);
  }

  receiveTurnStarted(ref: TurnStarted): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "started", ref });
      return;
    }
    if (this.phase !== "live") return;
    if (ref.redaction_version > this.redactionVersion) {
      this.resnapshot();
      return;
    }
    if (ref.redaction_version < this.redactionVersion) return;
    const key = turnKey(ref.run_id, ref.turn_id);
    if (this.finalizedTurns.has(key) || this.activeTurns.has(key)) return;
    if (ref.state_version < this.stateVersion || ref.room_seq < this.roomSeq) return;
    this.activeTurns.add(key);
    this.liveStartedTurns.set(key, ref.state_version);
    this.revision += 1;
  }

  receiveTurnEnded(ref: TurnRef): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "ended", ref });
      return;
    }
    if (this.phase !== "live") return;
    this.finalize(turnKey(ref.run_id, ref.turn_id));
  }

  /** Applies a full typed `room:state_updated` projection only when its `state_version` is newer. */
  receiveRoomStateUpdated(update: RoomStateUpdated): void {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "state", update });
      return;
    }
    if (this.phase !== "live") return;
    if (update.redaction_version > this.redactionVersion) {
      this.resnapshot();
      return;
    }
    if (update.redaction_version < this.redactionVersion) return;
    if (update.state_version <= this.stateVersion) return;
    this.stateVersion = update.state_version;
    this.driver = update.driver;
    this.worktreeClaim = update.worktree_claim;
    this.gddStage = update.gdd_stage;
    this.plan = update.plan;
    this.diff = update.diff;
    this.activeRuns = update.active_runs;
    this.activeRunsLoaded = true;
    this.pendingApprovals = update.pending_approvals;
    this.pendingApprovalsLoaded = true;
    this.applyLatestSwitch(update.latest_switch);
    this.reconcileActiveTurns(update.active_turns, update.state_version, false);
    this.revision += 1;
  }

  /** HTTP redaction receipt carried a newer `redaction_version`: clear redacted rendering immediately. */
  noteRedactionVersion(version: number): void {
    if (version <= this.redactionVersion) return;
    if (this.phase === "live") {
      this.resnapshot();
      return;
    }
    this.clearRenderedRoom();
    this.revision += 1;
    if (this.phase === "joining") this.resnapshotAfterJoin = true;
  }

  /** Admits only the next `chunk_seq` of an active turn; duplicate/out-of-order chunks are dropped. */
  receiveTokenDelta(delta: TokenDelta): DeltaOutcome {
    if (this.phase === "joining") {
      this.bufferDuringJoin({ t: "delta", delta });
      return "buffered";
    }
    if (this.phase !== "live") return "inactive";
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
    if (hidden) return;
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
   * `unknown` command returns it to `pending` with its original payload.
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

  /** Re-registers a command sent by an earlier mount whose receipt never arrived; retry-safe as `unknown`. */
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
      outcome: receipt.outcome ?? entry.outcome,
      switchId,
    });
    if (receipt.driver !== undefined) this.adoptDriver(receipt.driver);
    this.revision += 1;
  }

  commandRejected(rejection: CommandRejection): void {
    const entry = this.commands.get(rejection.client_msg_id);
    if (entry?.status !== "pending" && entry?.status !== "unknown") return;
    this.commands.set(rejection.client_msg_id, { ...entry, status: "rejected", reason: rejection.error });
    this.revision += 1;
  }

  /** Older history page ending right before the window start. */
  prependHistory(page: EventsPage): boolean {
    if (this.phase !== "live" || page.redaction_version !== this.redactionVersion) return false;
    const first = this.entries[0];
    if (first === undefined) return false;
    const older = contiguousAscending(page.events, (frame) => frame.seq < first.seq);
    if (older?.at(-1)?.seq !== first.seq - 1) return false;
    const added = older.map(toEntry);
    this.entries = [...added, ...this.entries];
    for (const entry of added) this.windowBytes += entry.bytes;
    this.followTail = false;
    this.trimWindow("end");
    this.revision += 1;
    return true;
  }

  /** Newer history page starting right after the window end while `hasNewer`. */
  appendHistory(page: EventsPage): boolean {
    if (this.phase !== "live" || page.redaction_version !== this.redactionVersion) return false;
    const last = this.entries.at(-1);
    if (last === undefined || !this.hasNewer) return false;
    const newer = contiguousAscending(page.events, (frame) => frame.seq > last.seq && frame.seq <= this.roomSeq);
    if (newer?.[0]?.seq !== last.seq + 1) return false;
    const added = newer.map(toEntry);
    this.entries = [...this.entries, ...added];
    for (const entry of added) this.windowBytes += entry.bytes;
    const tail = this.entries.at(-1);
    this.hasNewer = tail !== undefined && tail.seq < this.roomSeq;
    this.trimWindow("start");
    this.revision += 1;
    return true;
  }

  /** Replaces the window with one contiguous history slice (jump to the live tail or restore position). */
  replaceWindow(page: EventsPage): boolean {
    if (this.phase !== "live" || page.redaction_version !== this.redactionVersion) return false;
    const slice = contiguousAscending(page.events, (frame) => frame.seq <= this.roomSeq);
    const last = slice?.at(-1);
    if (slice === null || last === undefined) return false;
    this.entries = slice.map(toEntry);
    this.windowBytes = this.entries.reduce((sum, entry) => sum + entry.bytes, 0);
    this.hasNewer = last.seq < this.roomSeq;
    this.followTail = !this.hasNewer;
    this.trimWindow(this.followTail ? "start" : "end");
    this.revision += 1;
    return true;
  }

  setFollowTail(follow: boolean): void {
    this.followTail = follow;
  }

  private startJoin(afterSeq: number): void {
    this.phase = "joining";
    this.joiningKind = "join";
    this.resnapshotAfterJoin = false;
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    this.host.join(afterSeq, this.redactionVersion);
  }

  /** One authoritative snapshot replacement; coalesces while a join or snapshot request is in flight. */
  private resnapshot(): void {
    if (this.phase === "joining") {
      if (this.joiningKind === "join") this.resnapshotAfterJoin = true;
      return;
    }
    if (this.phase !== "live") return;
    this.phase = "joining";
    this.joiningKind = "snapshot";
    this.resnapshotAfterJoin = false;
    this.joinBuffer = [];
    this.joinBufferOverflowed = false;
    this.clearRenderedRoom();
    this.revision += 1;
    this.host.pullSnapshot();
  }

  /** Clears timeline/event rendering and tentative previews so stale or redacted text never renders. */
  private clearRenderedRoom(): void {
    this.clearPreviews();
    this.entries = [];
    this.windowBytes = 0;
    this.hasNewer = false;
    this.followTail = true;
  }

  private clearPreviews(): void {
    this.streamingBuffers.clear();
    this.hiddenBuffers.clear();
    this.dirtyStreams.clear();
  }

  private bufferDuringJoin(item: JoinBuffered): void {
    if (this.joinBuffer.length >= JOIN_BUFFER_CAP) {
      this.joinBufferOverflowed = true;
      return;
    }
    this.joinBuffer.push(item);
  }

  private applySnapshot(snapshot: JoinSnapshot): void {
    this.roomSeq = snapshot.room_seq;
    this.stateVersion = snapshot.state_version;
    this.redactionVersion = snapshot.redaction_version;
    this.driver = snapshot.driver;
    this.worktreeClaim = snapshot.worktree_claim;
    this.plan = snapshot.plan;
    this.diff = snapshot.diff;
    this.gddStage = snapshot.gdd_stage;
    this.activeRuns = snapshot.active_runs;
    this.activeRunsLoaded = true;
    this.pendingApprovals = snapshot.pending_approvals;
    this.pendingApprovalsLoaded = true;
    this.applyLatestSwitch(snapshot.latest_switch);
    this.clearPreviews();
    this.entries = snapshot.recent_events
      .filter((frame) => frame.seq <= snapshot.room_seq)
      .toSorted((a, b) => a.seq - b.seq)
      .map(toEntry);
    this.windowBytes = this.entries.reduce((sum, entry) => sum + entry.bytes, 0);
    this.hasNewer = false;
    this.followTail = true;
    this.trimWindow("start");
    for (const ref of snapshot.finalized_turns) this.finalizedTurns.add(turnKey(ref.run_id, ref.turn_id));
    for (const entry of this.entries) {
      if (entry.type === "event") this.reconcileCommandFromEvent(entry.event);
    }
    this.reconcileActiveTurns(snapshot.active_turns, snapshot.state_version, true);
    this.revision += 1;
  }

  /** Returns false when the delta could not be applied contiguously and a snapshot replacement was requested. */
  private applyDelta(delta: JoinDelta): boolean {
    if (
      delta.room_seq < this.roomSeq ||
      delta.state_version < this.stateVersion ||
      delta.redaction_version !== this.redactionVersion ||
      delta.projection.state_version !== delta.state_version
    ) {
      this.resnapshot();
      return false;
    }
    const frames = delta.events.toSorted((a, b) => a.seq - b.seq);
    let index = 0;
    while (this.roomSeq < delta.room_seq) {
      if (this.phase !== "live") return false;
      const nextSeq = this.roomSeq + 1;
      while (index < frames.length && (frames[index]?.seq ?? 0) <= this.roomSeq) index += 1;
      const frame = frames[index];
      if (frame === undefined || frame.seq !== nextSeq) {
        this.resnapshot();
        return false;
      }
      this.applySequenced(frame);
      index += 1;
    }
    if (this.phase !== "live") return false;
    if (delta.state_version > this.stateVersion) this.applyProjection(delta.projection);
    this.reconcileActiveTurns(delta.active_turns, delta.state_version, true);
    this.revision += 1;
    return true;
  }

  private applyProjection(projection: RoomProjection): void {
    this.stateVersion = projection.state_version;
    this.driver = projection.driver;
    this.worktreeClaim = projection.worktree_claim;
    this.gddStage = projection.gdd_stage;
    this.plan = projection.plan;
    this.diff = projection.diff;
    this.activeRuns = projection.active_runs;
    this.activeRunsLoaded = true;
    this.pendingApprovals = projection.pending_approvals;
    this.pendingApprovalsLoaded = true;
    this.applyLatestSwitch(projection.latest_switch);
  }

  private applyLatestSwitch(latest: LatestSwitchProjection | null): void {
    this.latestSwitch = latest;
    if (latest === null) {
      this.switchProgress = new Map();
      this.latestSwitchReceipt = null;
      return;
    }
    const entry = switchProgressFromProjection(latest);
    this.switchProgress = new Map([[entry.switchId, entry]]);
    this.latestSwitchReceipt = entry.receipt ?? null;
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
      for (const [key, startedVersion] of this.liveStartedTurns) {
        if (incoming.has(key) || this.finalizedTurns.has(key)) continue;
        if (startedVersion === null || stateVersion === null || stateVersion <= startedVersion) incoming.add(key);
        else this.liveStartedTurns.delete(key);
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

  private applySequenced(frame: SequencedFrame): void {
    if (isTombstone(frame)) {
      this.roomSeq = frame.seq;
      this.appendToWindow(toEntry(frame));
      this.revision += 1;
      return;
    }
    if (frame.kind === "redaction_applied") {
      const redaction = frame.payload;
      if (redaction.redaction_version !== this.redactionVersion + 1) {
        this.resnapshot();
        return;
      }
      this.redactionVersion = redaction.redaction_version;
      this.evictRedacted(redaction.target_event_id);
    }
    this.roomSeq = frame.seq;
    this.reconcileFromEvent(frame);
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

  private evictRedacted(targetEventId: string): void {
    const index = this.entries.findIndex((entry) => entry.type === "event" && entry.key === targetEventId);
    const victim = this.entries[index];
    if (victim?.type !== "event") return;
    const tombstone: QuarantinedTombstone = {
      seq: victim.seq,
      id: victim.event.id,
      kind: "quarantined_tombstone",
      redacted_event_id: victim.key,
      occurred_at: victim.event.occurred_at,
    };
    const entry = toEntry(tombstone);
    const next = this.entries.slice();
    next[index] = entry;
    this.windowBytes += entry.bytes - victim.bytes;
    this.entries = next;
  }

  private reconcileCommandFromEvent(event: RoomEvent): void {
    if (event.client_msg_id == null) return;
    const command = this.commands.get(event.client_msg_id);
    if (command === undefined) return;
    const switchId = switchIdOf(event);
    if (command.status !== "synced" || (command.switchId == null && switchId !== null)) {
      this.commands.set(event.client_msg_id, {
        ...command,
        status: "synced",
        reason: null,
        seq: event.seq,
        switchId: command.switchId ?? switchId,
      });
    }
  }

  private reconcileFromEvent(event: RoomEvent): void {
    this.reconcileCommandFromEvent(event);
    if (FINALIZING_KINDS[event.kind] === true && event.source_run_id != null && event.source_turn_id != null) {
      this.finalize(turnKey(event.source_run_id, event.source_turn_id));
    }
    if (event.kind === "plan_updated") {
      this.plan = event.payload.items;
    }
    if (event.kind === "approval_state") {
      this.pendingApprovalsLoaded = true;
      this.pendingApprovals = applyApprovalStateEvent(this.pendingApprovals, event);
    }
    const driver = driverOf(event, this.driver?.execution_mode ?? "interactive");
    if (driver !== null) this.adoptDriver(driver);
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
