import { afterEach, describe, expect, it, vi } from "vitest";
import { connectFleetPresence, type FleetPresenceStatus } from "./fleet-presence.ts";
import { disconnectSharedPortalSocket, sharedPortalSocket } from "./workroom-socket.ts";

interface FakeChannel {
  readonly handlers: Map<string, (payload: unknown) => void>;
  readonly join: () => unknown;
  readonly leave: () => unknown;
  readonly joinCalls: () => number;
  readonly leaveCalls: () => number;
  readonly on: (event: string, cb: (payload: unknown) => void) => number;
  readonly onError: (cb: () => void) => void;
  readonly onClose: () => void;
  readonly state: string;
  readonly joinRef: () => string;
  triggerError: () => void;
}

function makeFakeChannel(): FakeChannel {
  const handlers = new Map<string, (payload: unknown) => void>();
  let errorCb: (() => void) | null = null;
  let joinCount = 0;
  let leaveCount = 0;
  const joinPush = { receive: () => joinPush };
  return {
    handlers,
    join: () => {
      joinCount += 1;
      return joinPush;
    },
    leave: () => {
      leaveCount += 1;
    },
    joinCalls: () => joinCount,
    leaveCalls: () => leaveCount,
    on: (event, cb) => {
      handlers.set(event, cb);
      return 1;
    },
    onError: (cb: () => void) => {
      errorCb = cb;
    },
    onClose: () => undefined,
    state: "joined",
    joinRef: () => "1",
    triggerError: () => errorCb?.(),
  };
}

function presenceMeta(id: string): { metas: { phx_ref: string }[] } {
  return { metas: [{ phx_ref: `ref-${id}` }] };
}

afterEach(() => {
  disconnectSharedPortalSocket();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("connectFleetPresence shared topic lifecycle", () => {
  it("recovers cleanly on retry when initial ws-grant / ensureConnected fails", async () => {
    const managed = sharedPortalSocket();
    const firstChannel = makeFakeChannel();
    const secondChannel = makeFakeChannel();
    vi.spyOn(managed.socket, "isConnected").mockReturnValue(false);
    const ensureSpy = vi.spyOn(managed, "ensureConnected").mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const channelSpy = vi
      .spyOn(managed.socket, "channel")
      .mockReturnValueOnce(firstChannel as never)
      .mockReturnValueOnce(secondChannel as never);

    const statusesA: FleetPresenceStatus[] = [];
    const handleA = connectFleetPresence("team-recover", {
      onOnlineIds: () => undefined,
      onStatus: (s) => statusesA.push(s),
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(statusesA).toEqual(["connecting", "disconnected"]);
    expect(firstChannel.joinCalls()).toBe(0);
    expect(firstChannel.leaveCalls()).toBe(1);

    const statusesB: FleetPresenceStatus[] = [];
    const onlineSnapshotsB: ReadonlySet<string>[] = [];
    const handleB = connectFleetPresence("team-recover", {
      onOnlineIds: (ids) => onlineSnapshotsB.push(ids),
      onStatus: (s) => statusesB.push(s),
    });
    await Promise.resolve();
    await Promise.resolve();

    expect(ensureSpy).toHaveBeenCalledTimes(2);
    expect(channelSpy).toHaveBeenCalledTimes(2);
    expect(secondChannel.joinCalls()).toBe(1);
    secondChannel.handlers.get("presence_state")?.({ "inst-a": presenceMeta("a"), "inst-b": presenceMeta("b") });
    expect(statusesB).toContain("live");
    expect(onlineSnapshotsB.at(-1)).toEqual(new Set(["inst-a", "inst-b"]));

    handleA.dispose();
    expect(secondChannel.leaveCalls()).toBe(0);
    handleB.dispose();
    expect(secondChannel.leaveCalls()).toBe(1);
  });

  it("reference-counts concurrent subscribers and leaves only when the last subscriber disposes", () => {
    const managed = sharedPortalSocket();
    const channel = makeFakeChannel();
    vi.spyOn(managed.socket, "isConnected").mockReturnValue(true);
    const channelSpy = vi.spyOn(managed.socket, "channel").mockReturnValue(channel as never);

    const seenA: ReadonlySet<string>[] = [];
    const seenB: ReadonlySet<string>[] = [];
    const statusesB: FleetPresenceStatus[] = [];

    const handleA = connectFleetPresence("team-shared", {
      onOnlineIds: (ids) => seenA.push(ids),
      onStatus: () => undefined,
    });
    channel.handlers.get("presence_state")?.({ "inst-1": presenceMeta("1") });

    const handleB = connectFleetPresence("team-shared", {
      onOnlineIds: (ids) => seenB.push(ids),
      onStatus: (s) => statusesB.push(s),
    });

    expect(channelSpy).toHaveBeenCalledTimes(1);
    expect(statusesB).toEqual(["live"]);
    expect(seenB).toEqual([new Set(["inst-1"])]);

    handleA.dispose();
    expect(channel.leaveCalls()).toBe(0);

    channel.handlers.get("presence_diff")?.({ joins: { "inst-2": presenceMeta("2") }, leaves: {} });
    expect(seenA).toHaveLength(1);
    expect(seenB.at(-1)).toEqual(new Set(["inst-1", "inst-2"]));

    handleB.dispose();
    expect(channel.leaveCalls()).toBe(1);
  });

  it("recreates the shared topic when the portal socket is replaced after disconnect", () => {
    const firstManaged = sharedPortalSocket();
    const firstChannel = makeFakeChannel();
    vi.spyOn(firstManaged.socket, "isConnected").mockReturnValue(true);
    vi.spyOn(firstManaged.socket, "channel").mockReturnValue(firstChannel as never);
    vi.spyOn(firstManaged.socket, "disconnect").mockImplementation(() => undefined);

    const handleA = connectFleetPresence("team-swap", {
      onOnlineIds: () => undefined,
      onStatus: () => undefined,
    });

    disconnectSharedPortalSocket();

    const secondManaged = sharedPortalSocket();
    const secondChannel = makeFakeChannel();
    vi.spyOn(secondManaged.socket, "isConnected").mockReturnValue(true);
    const secondChannelSpy = vi.spyOn(secondManaged.socket, "channel").mockReturnValue(secondChannel as never);

    const handleB = connectFleetPresence("team-swap", {
      onOnlineIds: () => undefined,
      onStatus: () => undefined,
    });

    expect(firstChannel.leaveCalls()).toBe(1);
    expect(secondChannelSpy).toHaveBeenCalledTimes(1);
    expect(secondChannel.joinCalls()).toBe(1);

    handleA.dispose();
    expect(secondChannel.leaveCalls()).toBe(0);
    handleB.dispose();
    expect(secondChannel.leaveCalls()).toBe(1);
  });
});
