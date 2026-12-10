import { Presence } from "phoenix";
import { sharedPortalSocket } from "./workroom-socket.ts";

export type FleetPresenceStatus = "connecting" | "live" | "disconnected";

export interface FleetPresenceHandle {
  readonly dispose: () => void;
}

/**
 * Joins the team-scoped `fleet:<teamId>` Phoenix Presence channel for advisory
 * online/disconnected daemon status (P2-05). Never mutates durable enrollment state.
 */
export function connectFleetPresence(
  teamId: string,
  callbacks: {
    readonly onOnlineIds: (ids: ReadonlySet<string>) => void;
    readonly onStatus: (status: FleetPresenceStatus) => void;
  },
): FleetPresenceHandle {
  let disposed = false;
  const managed = sharedPortalSocket();
  const socket = managed.socket;
  const channel = socket.channel(`fleet:${teamId}`, {});
  const presence = new Presence(channel);

  const publish = (): void => {
    if (disposed) return;
    const ids = new Set<string>();
    presence.list((id: string) => {
      ids.add(id);
      return id;
    });
    callbacks.onOnlineIds(ids);
  };

  presence.onSync(publish);
  channel.onError(() => {
    if (!disposed) callbacks.onStatus("disconnected");
  });
  channel.onClose(() => {
    if (!disposed) callbacks.onStatus("disconnected");
  });

  const joinChannel = (): void => {
    if (disposed) return;
    callbacks.onStatus("connecting");
    channel
      .join()
      .receive("ok", () => {
        if (!disposed) {
          callbacks.onStatus("live");
          publish();
        }
      })
      .receive("error", () => {
        if (!disposed) callbacks.onStatus("disconnected");
      })
      .receive("timeout", () => {
        if (!disposed) callbacks.onStatus("disconnected");
      });
  };

  if (socket.isConnected()) {
    joinChannel();
  } else {
    callbacks.onStatus("connecting");
    void managed.ensureConnected().then((ok) => {
      if (disposed) return;
      if (ok) joinChannel();
      else callbacks.onStatus("disconnected");
    });
  }

  return {
    dispose: () => {
      disposed = true;
      channel.leave();
    },
  };
}
