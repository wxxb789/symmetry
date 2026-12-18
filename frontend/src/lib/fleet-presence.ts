import { Presence, type Channel, type Socket } from "phoenix";
import { PROTOCOL_VERSION } from "./protocol.ts";
import { sharedPortalSocket } from "./workroom-socket.ts";

export type FleetPresenceStatus = "connecting" | "live" | "disconnected";

export interface FleetPresenceHandle {
  readonly dispose: () => void;
}

interface FleetPresenceCallbacks {
  readonly onOnlineIds: (ids: ReadonlySet<string>) => void;
  readonly onStatus: (status: FleetPresenceStatus) => void;
}

interface SharedPresenceTopic {
  readonly socket: Socket;
  readonly channel: Channel;
  readonly subscribers: Set<FleetPresenceCallbacks>;
  status: FleetPresenceStatus;
  onlineIds: ReadonlySet<string> | null;
  disposed: boolean;
}

const activeTopics = new Map<string, SharedPresenceTopic>();

/**
 * Joins the team-scoped `fleet:<teamId>` Phoenix Presence channel for advisory
 * online/disconnected daemon status (P2-05). Never mutates durable enrollment state.
 * Multiple callers for the same `teamId` share one Phoenix channel subscription.
 */
export function connectFleetPresence(teamId: string, callbacks: FleetPresenceCallbacks): FleetPresenceHandle {
  const topicKey = `fleet:${teamId}`;
  const managed = sharedPortalSocket();
  const socket = managed.socket;
  let entry = activeTopics.get(topicKey);
  if (entry !== undefined && entry.socket !== socket) {
    entry.disposed = true;
    entry.subscribers.clear();
    entry.channel.leave();
    activeTopics.delete(topicKey);
    entry = undefined;
  }
  if (entry === undefined) {
    const channel = socket.channel(topicKey, { protocol_version: PROTOCOL_VERSION });
    const presence = new Presence(channel);
    const created: SharedPresenceTopic = {
      socket,
      channel,
      subscribers: new Set<FleetPresenceCallbacks>([callbacks]),
      status: "connecting",
      onlineIds: null,
      disposed: false,
    };
    activeTopics.set(topicKey, created);
    entry = created;

    const emitStatus = (status: FleetPresenceStatus): void => {
      if (created.disposed) return;
      created.status = status;
      if (status !== "live") created.onlineIds = null;
      for (const subscriber of Array.from(created.subscribers)) subscriber.onStatus(status);
    };

    const publish = (): void => {
      if (created.disposed) return;
      const ids = new Set<string>();
      presence.list((id: string) => {
        ids.add(id);
        return id;
      });
      // R3-P3-01: Mark `live` and publish IDs ONLY once the fresh join's Presence state
      // has synchronized (`presence_state` / `presence_diff`), never from stale join ACK state.
      created.status = "live";
      created.onlineIds = ids;
      for (const subscriber of Array.from(created.subscribers)) {
        subscriber.onStatus("live");
        subscriber.onOnlineIds(new Set(ids));
      }
    };

    presence.onSync(publish);
    channel.onError(() => emitStatus("disconnected"));
    channel.onClose(() => emitStatus("disconnected"));

    const joinChannel = (): void => {
      if (created.disposed) return;
      emitStatus("connecting");
      channel
        .join()
        .receive("error", () => emitStatus("disconnected"))
        .receive("timeout", () => emitStatus("disconnected"));
    };

    const abandonTopic = (): void => {
      if (created.disposed) return;
      emitStatus("disconnected");
      created.disposed = true;
      created.subscribers.clear();
      if (activeTopics.get(topicKey) === created) activeTopics.delete(topicKey);
      channel.leave();
    };

    if (socket.isConnected()) {
      joinChannel();
    } else {
      emitStatus("connecting");
      void managed.ensureConnected().then((ok) => {
        if (created.disposed) return;
        if (ok) joinChannel();
        else abandonTopic();
      });
    }
  } else {
    entry.subscribers.add(callbacks);
    callbacks.onStatus(entry.status);
    if (entry.status === "live" && entry.onlineIds !== null) {
      callbacks.onOnlineIds(new Set(entry.onlineIds));
    }
  }

  const active = entry;
  let disposed = false;

  return {
    dispose: () => {
      if (disposed) return;
      disposed = true;
      active.subscribers.delete(callbacks);
      if (active.subscribers.size === 0 && !active.disposed) {
        active.disposed = true;
        if (activeTopics.get(topicKey) === active) activeTopics.delete(topicKey);
        active.channel.leave();
      }
    },
  };
}
