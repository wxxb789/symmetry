import type { JSX } from "@solidjs/web";
import { useParams } from "@solidjs/router";
import { createEffect, createSignal, onSettled, Show, untrack, useContext } from "solid-js";
import { requestJson } from "../lib/api.ts";
import { fetchWorkroomOverview } from "../lib/portal-api.ts";
import type { WorkroomOverview } from "../lib/portal-schemas.ts";
import { EventsPage } from "../lib/wire-schemas.ts";
import { connectWorkroom, type ConnectionState } from "../lib/workroom-socket.ts";
import { SessionContext } from "../shell/session.tsx";
import type { WorkroomSource } from "./source.ts";
import { WorkroomPage } from "./workroom-page.tsx";

function LiveWorkroom(props: { readonly id: string }): JSX.Element {
  const user = useContext(SessionContext);
  const id = untrack(() => props.id);
  const [state, setState] = createSignal<ConnectionState>("connecting");
  const [overview, setOverview] = createSignal<WorkroomOverview | null>(null);
  const connection = connectWorkroom(id);
  connection.onState((next) => setState(next));
  const loadOverview = (signal?: AbortSignal): void => {
    void fetchWorkroomOverview(id, signal).then((res) => {
      if (!signal?.aborted && res.ok) setOverview(res.data);
    });
  };
  onSettled(() => {
    const controller = new AbortController();
    loadOverview(controller.signal);
    return () => {
      controller.abort();
      connection.dispose();
    };
  });
  let lastRefreshedDriverId: string | null = null;
  createEffect(
    () => ({
      driverId: connection.view.driver()?.driver_user_id ?? null,
      current: overview(),
    }),
    ({ driverId, current }) => {
      if (driverId === null || driverId === user.id || driverId === lastRefreshedDriverId || current === null) return;
      const known = current.driver_user_id === driverId || current.teammates.some((member) => member.id === driverId);
      if (!known) {
        lastRefreshedDriverId = driverId;
        loadOverview();
      }
    },
  );
  const source: WorkroomSource = {
    workroomId: id,
    channel: connection.channel,
    view: connection.view,
    state,
    send: connection.send,
    history: async (fromSeq, toSeq, signal) => {
      const limit = Math.min(500, Math.max(1, toSeq - fromSeq + 1));
      const query = new URLSearchParams({ after_seq: String(fromSeq - 1), to_seq: String(toSeq), limit: String(limit) });
      const page = await requestJson(EventsPage, `/api/v2/workrooms/${encodeURIComponent(id)}/events?${query.toString()}`, { signal });
      return page.ok ? page.data : null;
    },
  };
  return (
    <WorkroomPage
      source={source}
      meta={{
        repo: overview()?.project_slug ?? "symmetry",
        reference: overview()?.reference ?? id.slice(0, 8),
        title: overview()?.title ?? "Workroom",
        hostHostname: overview()?.host_hostname ?? null,
        teammates: overview()?.teammates ?? [],
        ownedInstances: overview()?.owned_instances ?? [],
        relayTransfers: overview()?.relay_transfers ?? [],
        currentUserName: user.display_name,
        driverUserId: overview()?.driver_user_id ?? null,
        driverName: overview()?.driver_name ?? null,
        onRelayConsented: () => loadOverview(),
      }}
      userId={user.id}
    />
  );
}

export default function WorkroomRoute(): JSX.Element {
  const params = useParams();
  return (
    <Show when={params["id"]} keyed>
      {(id) => <LiveWorkroom id={id} />}
    </Show>
  );
}
