// Solid projection of a WorkroomChannel (frontend-solid2-ui-dx.md §4).
//
// The reducer stays plain TypeScript; this module pulls its state into
// property-level Solid stores so each mounted row depends only on its own key:
// `rows[key]` changes when that row's model changes (redaction, reconciliation),
// `streamText[key]` changes once per animation frame for a streaming turn. Appends,
// window slides and streaming growth never notify an unrelated row (Gate 3).
//
// Stream text flushes on requestAnimationFrame. While the tab is hidden the
// reducer coalesces deltas instead (rAF is paused) and the store flushes once when
// the tab becomes visible.

import { createSignal, createStore, onSettled, type Accessor, type Signal } from "solid-js";
import type { CommandEntry, TimelineEntry, TurnKey, WorkroomChannel } from "./workroom-channel.ts";
import type { DriverState, RoomEvent } from "./wire-schemas.ts";

export type RowModel =
  | { readonly kind: "event"; readonly key: string; readonly seq: number; readonly event: RoomEvent }
  | { readonly kind: "tombstone"; readonly key: string; readonly seq: number }
  | { readonly kind: "stream"; readonly key: string; readonly turnKey: TurnKey; readonly runId: string; readonly turnId: string }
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
  readonly plan: Accessor<unknown>;
  readonly worktreeClaim: Accessor<unknown>;
  readonly commands: Accessor<readonly CommandEntry[]>;
  readonly hasNewer: Accessor<boolean>;
  readonly windowStartSeq: Accessor<number>;
  /** Pulls reducer changes into the stores (call after every reducer input). */
  readonly sync: () => void;
  /** Applies dirty stream text now (the rAF callback; tests call it directly). */
  readonly flushStreams: () => void;
}

export function createWorkroomView(channel: WorkroomChannel, options: { readonly scheduleFrame?: (cb: () => void) => void } = {}): WorkroomView {
  const scheduleFrame = options.scheduleFrame ?? ((cb: () => void) => requestAnimationFrame(cb));
  const [keys, setKeys] = createSignal<readonly string[]>([]);
  const rowSignals = new Map<string, Signal<RowModel | undefined>>();
  const [streamText, setStreamText] = createStore<Record<string, string>>({});
  const [driver, setDriver] = createSignal<DriverState | null>(null);
  const [plan, setPlan] = createSignal<unknown>(null);
  const [worktreeClaim, setWorktreeClaim] = createSignal<unknown>(null);
  const [commands, setCommands] = createSignal<readonly CommandEntry[]>([]);
  const [hasNewer, setHasNewer] = createSignal(false);
  const [entries, setEntries] = createSignal<readonly TimelineEntry[]>([]);
  let current = new Map<string, RowModel>();
  const [windowStartSeq, setWindowStartSeq] = createSignal(0);

  const entryModels = new WeakMap<TimelineEntry, RowModel>();
  const streamModels = new Map<TurnKey, RowModel>();
  const pendingModels = new Map<string, { command: CommandEntry; model: RowModel }>();
  let lastRevision = -1;
  let frameRequested = false;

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
        if (model === undefined) {
          model = { kind: "stream", key: `stream:${turnKey}`, turnKey, runId: buffer.runId, turnId: buffer.turnId };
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
        // Store records drop a key by deleting it; the key set is the reducer's turn keys.
        // eslint-disable-next-line @typescript-eslint/no-dynamic-delete
        if (!channel.streamingBuffers.has(key)) delete draft[key];
      }
    });
    setKeys(nextKeys);
    setEntries(channel.entries);
    setDriver(channel.driver);
    setPlan(() => channel.plan);
    setWorktreeClaim(() => channel.worktreeClaim);
    setCommands([...channel.commands.values()]);
    setHasNewer(channel.hasNewer);
    setWindowStartSeq(channel.entries[0]?.seq ?? 0);
  }

  function flushStreams(): void {
    frameRequested = false;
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
    if (channel.revision !== lastRevision) {
      lastRevision = channel.revision;
      project();
    }
    if (!frameRequested && !channel.hidden) {
      frameRequested = true;
      scheduleFrame(flushStreams);
    }
  }

  // Hidden tabs pause rAF: the reducer coalesces deltas meanwhile, and the switch
  // back to visible flushes them (or resnapshots after an overflow) in one frame.
  onSettled(() => {
    const onVisibility = (): void => {
      channel.setHidden(document.visibilityState === "hidden");
      sync();
    };
    channel.setHidden(document.visibilityState === "hidden");
    document.addEventListener("visibilitychange", onVisibility);
    return () => document.removeEventListener("visibilitychange", onVisibility);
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
    commands,
    hasNewer,
    windowStartSeq,
    sync,
    flushStreams,
  };
}
