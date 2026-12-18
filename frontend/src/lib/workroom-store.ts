import { createSignal, createStore, onSettled, type Accessor, type Signal } from "solid-js";
import type { CommandEntry, SwitchProgressEntry, TimelineEntry, TurnKey, WorkroomChannel } from "./workroom-channel.ts";
import type { FidelityReceiptView } from "./switch-receipt.ts";
import type {
  ActiveRunProjection,
  DriverState,
  GddStageProjection,
  LatestSwitchProjection,
  PendingApprovalProjection,
  PlanItem,
  RoomEvent,
  WorktreeClaimProjection,
  WorktreeDiffProjection,
} from "./wire-schemas.ts";

export type RowModel =
  | { readonly kind: "event"; readonly key: string; readonly seq: number; readonly event: RoomEvent }
  | { readonly kind: "tombstone"; readonly key: string; readonly seq: number }
  | { readonly kind: "stream"; readonly key: string; readonly turnKey: TurnKey; readonly runId: string; readonly turnId: string; readonly incomplete: boolean }
  | { readonly kind: "pending"; readonly key: string; readonly command: CommandEntry };

export interface WorkroomView {
  readonly keys: Accessor<readonly string[]>;
  /** One row's model; tracks only that key (a per-key signal, never a store proxy). */
  readonly row: (key: string) => RowModel | undefined;
  /** The reducer's window as one value (for whole-window derivations; one dependency, not 600). */
  readonly entries: Accessor<readonly TimelineEntry[]>;
  /** Untracked model lookup for non-reactive callers (size estimates). */
  readonly peek: (key: string) => RowModel | undefined;
  readonly streamText: Readonly<Record<string, string>>;
  readonly driver: Accessor<DriverState | null>;
  readonly plan: Accessor<readonly PlanItem[]>;
  readonly worktreeClaim: Accessor<WorktreeClaimProjection | null>;
  readonly diff: Accessor<WorktreeDiffProjection | null>;
  readonly gddStage: Accessor<GddStageProjection | null>;
  /** Undefined until loaded from snapshot or live room state; `[]` is an authoritative empty list. */
  readonly activeRuns: Accessor<readonly ActiveRunProjection[] | undefined>;
  /** Undefined until loaded from snapshot or live projection; `[]` is an authoritative empty list. */
  readonly pendingApprovals: Accessor<readonly PendingApprovalProjection[] | undefined>;
  readonly latestSwitch: Accessor<LatestSwitchProjection | null>;
  readonly activeTurnCount: Accessor<number>;
  readonly commands: Accessor<readonly CommandEntry[]>;
  /** Viewport-independent switch progress derived strictly from the projection's `latest_switch`. */
  readonly switchProgress: Accessor<ReadonlyMap<string, SwitchProgressEntry>>;
  /** Latest switch receipt derived from the projection's `latest_switch`. */
  readonly latestSwitchReceipt: Accessor<FidelityReceiptView | null>;
  /** Pulls reducer changes into the stores (call after every reducer input). */
  readonly sync: () => void;
  /** Applies dirty stream text now (the rAF callback; tests call it directly). */
  readonly flushStreams: () => void;
}

/** Schedules one stream flush; returns how to cancel it (or nothing when it cannot be cancelled). */
export type FrameScheduler = (cb: () => void) => (() => void) | undefined;

const animationFrame: FrameScheduler = (cb) => {
  const handle = requestAnimationFrame(cb);
  return () => cancelAnimationFrame(handle);
};

const EMPTY_PLAN: readonly PlanItem[] = [];

export function createWorkroomView(channel: WorkroomChannel, options: { readonly scheduleFrame?: FrameScheduler } = {}): WorkroomView {
  const scheduleFrame = options.scheduleFrame ?? animationFrame;
  const [keys, setKeys] = createSignal<readonly string[]>([]);
  const rowSignals = new Map<string, Signal<RowModel | undefined>>();
  const [streamText, setStreamText] = createStore<Record<string, string>>({});
  const [driver, setDriver] = createSignal<DriverState | null>(null);
  const [plan, setPlan] = createSignal<readonly PlanItem[]>(EMPTY_PLAN);
  const [worktreeClaim, setWorktreeClaim] = createSignal<WorktreeClaimProjection | null>(null);
  const [diff, setDiff] = createSignal<WorktreeDiffProjection | null>(null);
  const [gddStage, setGddStage] = createSignal<GddStageProjection | null>(null);
  const [activeRuns, setActiveRuns] = createSignal<readonly ActiveRunProjection[] | undefined>(undefined);
  const [pendingApprovals, setPendingApprovals] = createSignal<readonly PendingApprovalProjection[] | undefined>(undefined);
  const [latestSwitch, setLatestSwitch] = createSignal<LatestSwitchProjection | null>(null);
  const [activeTurnCount, setActiveTurnCount] = createSignal<number>(0);
  const [commands, setCommands] = createSignal<readonly CommandEntry[]>([]);
  const [switchProgress, setSwitchProgress] = createSignal<ReadonlyMap<string, SwitchProgressEntry>>(new Map());
  const [latestSwitchReceipt, setLatestSwitchReceipt] = createSignal<FidelityReceiptView | null>(null);
  const [entries, setEntries] = createSignal<readonly TimelineEntry[]>([]);
  let current = new Map<string, RowModel>();

  const entryModels = new WeakMap<TimelineEntry, RowModel>();
  const streamModels = new Map<TurnKey, RowModel>();
  const pendingModels = new Map<string, { command: CommandEntry; model: RowModel }>();
  let lastRevision = -1;
  let prevDriver: DriverState | null = null;
  let prevPlan: readonly PlanItem[] = EMPTY_PLAN;
  let prevWorktreeClaim: WorktreeClaimProjection | null = null;
  let prevDiff: WorktreeDiffProjection | null = null;
  let prevGddStage: GddStageProjection | null = null;
  let prevActiveRuns: readonly ActiveRunProjection[] | undefined = undefined;
  let prevPendingApprovals: readonly PendingApprovalProjection[] | undefined = undefined;
  let prevLatestSwitch: LatestSwitchProjection | null = null;
  let prevActiveTurnCount = 0;
  let prevLatestSwitchReceipt: FidelityReceiptView | null = null;
  let prevSwitchProgress: ReadonlyMap<string, SwitchProgressEntry> = channel.switchProgress;
  let cancelFrame: (() => void) | undefined;
  let frameRequested = false;
  let disposed = false;

  const modelForEntry = (entry: TimelineEntry): RowModel => {
    let model = entryModels.get(entry);
    if (model === undefined) {
      model =
        entry.type === "event"
          ? { kind: "event", key: entry.key, seq: entry.seq, event: entry.event }
          : { kind: "tombstone", key: entry.key, seq: entry.seq };
      entryModels.set(entry, model);
    }
    return model;
  };

  function project(): void {
    const nextKeys: string[] = [];
    const nextModels = new Map<string, RowModel>();
    for (const entry of channel.entries) {
      nextKeys.push(entry.key);
      nextModels.set(entry.key, modelForEntry(entry));
    }
    if (!channel.hasNewer) {
      for (const [turnKey, buffer] of channel.streamingBuffers) {
        let model = streamModels.get(turnKey);
        if (model?.kind !== "stream" || model.incomplete !== buffer.incomplete) {
          model = { kind: "stream", key: `stream:${turnKey}`, turnKey, runId: buffer.runId, turnId: buffer.turnId, incomplete: buffer.incomplete };
          streamModels.set(turnKey, model);
        }
        nextKeys.push(model.key);
        nextModels.set(model.key, model);
      }
      for (const command of channel.commands.values()) {
        if (command.kind !== "post_message" || command.status === "synced") continue;
        let cached = pendingModels.get(command.clientMsgId);
        if (cached?.command !== command) {
          cached = { command, model: { kind: "pending", key: `pending:${command.clientMsgId}`, command } };
          pendingModels.set(command.clientMsgId, cached);
        }
        nextKeys.push(cached.model.key);
        nextModels.set(cached.model.key, cached.model);
      }
    }
    for (const turnKey of streamModels.keys()) if (!channel.streamingBuffers.has(turnKey)) streamModels.delete(turnKey);
    for (const id of pendingModels.keys()) {
      const command = channel.commands.get(id);
      if (command === undefined || command.status === "synced") pendingModels.delete(id);
    }
    for (const [key, signal] of rowSignals) {
      if (!nextModels.has(key)) {
        signal[1](undefined);
        rowSignals.delete(key);
      }
    }
    for (const [key, model] of nextModels) {
      const signal = rowSignals.get(key);
      if (signal === undefined) rowSignals.set(key, createSignal<RowModel | undefined>(model));
      else if (current.get(key) !== model) signal[1](model);
    }
    current = nextModels;
    setStreamText((draft) => {
      for (const key of Object.keys(draft)) {
        // eslint-disable-next-line @typescript-eslint/no-dynamic-delete
        if (!channel.streamingBuffers.has(key)) delete draft[key];
      }
    });
    setKeys(nextKeys);
    setEntries(channel.entries);
    if (channel.driver !== prevDriver) {
      prevDriver = channel.driver;
      setDriver(channel.driver);
    }
    if (channel.plan !== prevPlan) {
      prevPlan = channel.plan;
      setPlan(() => channel.plan);
    }
    if (channel.worktreeClaim !== prevWorktreeClaim) {
      prevWorktreeClaim = channel.worktreeClaim;
      setWorktreeClaim(() => channel.worktreeClaim);
    }
    if (channel.diff !== prevDiff) {
      prevDiff = channel.diff;
      setDiff(channel.diff);
    }
    if (channel.gddStage !== prevGddStage) {
      prevGddStage = channel.gddStage;
      setGddStage(channel.gddStage);
    }
    const nextRuns = channel.activeRunsLoaded ? channel.activeRuns : undefined;
    if (nextRuns !== prevActiveRuns) {
      prevActiveRuns = nextRuns;
      setActiveRuns(nextRuns);
    }
    const nextApprovals = channel.pendingApprovalsLoaded ? channel.pendingApprovals : undefined;
    if (nextApprovals !== prevPendingApprovals) {
      prevPendingApprovals = nextApprovals;
      setPendingApprovals(nextApprovals);
    }
    if (channel.latestSwitch !== prevLatestSwitch) {
      prevLatestSwitch = channel.latestSwitch;
      setLatestSwitch(channel.latestSwitch);
    }
    const turnCount = channel.activeTurns.size;
    if (turnCount !== prevActiveTurnCount) {
      prevActiveTurnCount = turnCount;
      setActiveTurnCount(turnCount);
    }
    if (channel.latestSwitchReceipt !== prevLatestSwitchReceipt) {
      prevLatestSwitchReceipt = channel.latestSwitchReceipt;
      setLatestSwitchReceipt(channel.latestSwitchReceipt);
    }
    if (channel.switchProgress !== prevSwitchProgress) {
      prevSwitchProgress = channel.switchProgress;
      setSwitchProgress(channel.switchProgress);
    }
    setCommands([...channel.commands.values()]);
  }

  function flushStreams(): void {
    frameRequested = false;
    cancelFrame = undefined;
    const dirty = channel.takeDirtyStreams();
    if (dirty.length === 0) return;
    setStreamText((draft) => {
      for (const key of dirty) {
        const buffer = channel.streamingBuffers.get(key);
        if (buffer !== undefined && draft[key] !== buffer.text) draft[key] = buffer.text;
      }
    });
  }

  function sync(): void {
    if (disposed) return;
    if (channel.revision !== lastRevision) {
      lastRevision = channel.revision;
      project();
    }
    if (!frameRequested && !channel.hidden) {
      frameRequested = true;
      cancelFrame = scheduleFrame(flushStreams);
    }
  }

  onSettled(() => {
    const onVisibility = (): void => {
      channel.setHidden(document.visibilityState === "hidden");
      sync();
    };
    channel.setHidden(document.visibilityState === "hidden");
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      disposed = true;
      cancelFrame?.();
      document.removeEventListener("visibilitychange", onVisibility);
    };
  });

  return {
    keys,
    row: (key) => {
      const signal = rowSignals.get(key);
      return signal === undefined ? current.get(key) : signal[0]();
    },
    entries,
    peek: (key) => current.get(key),
    streamText,
    driver,
    plan,
    worktreeClaim,
    diff,
    gddStage,
    activeRuns,
    pendingApprovals,
    latestSwitch,
    activeTurnCount,
    commands,
    switchProgress,
    latestSwitchReceipt,
    sync,
    flushStreams,
  };
}
