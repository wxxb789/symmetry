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
  const connection = connectWorkroom(id, { taskId: () => overview()?.task_id ?? null });
  connection.onState((next) => setState(next));
  let disposed = false;
  let overviewController: AbortController | null = null;
  let retryTimer: number | undefined;
  const [retryTick, setRetryTick] = createSignal(0);
  let inFlightDriverId: string | null = null;
  let retryDriverId: string | null = null;
  let driverRetryCount = 0;
  const resolvedDriverIds = new Set<string>();

  const loadOverview = (forDriverId?: string): void => {
    if (disposed) return;
    window.clearTimeout(retryTimer);
    overviewController?.abort();
    const controller = new AbortController();
    overviewController = controller;
    void fetchWorkroomOverview(id, controller.signal).then((res) => {
      if (disposed || controller.signal.aborted) return;
      if (forDriverId !== undefined && inFlightDriverId === forDriverId) inFlightDriverId = null;
      if (res.ok) {
        setOverview(res.data);
        if (forDriverId !== undefined) {
          resolvedDriverIds.add(forDriverId);
          retryDriverId = null;
          driverRetryCount = 0;
        }
        return;
      }
      if (forDriverId !== undefined) {
        if (retryDriverId !== forDriverId) {
          retryDriverId = forDriverId;
          driverRetryCount = 0;
        }
        if (driverRetryCount < 3) {
          driverRetryCount += 1;
          retryTimer = window.setTimeout(() => {
            if (!disposed) setRetryTick((n) => n + 1);
          }, 1500 * driverRetryCount);
        }
      }
    });
  };
  onSettled(() => {
    loadOverview();
    return () => {
      disposed = true;
      window.clearTimeout(retryTimer);
      overviewController?.abort();
      connection.dispose();
    };
  });
  createEffect(
    () => ({
      driverId: connection.view.driver()?.driver_user_id ?? null,
      current: overview(),
      retry: retryTick(),
    }),
    ({ driverId, current }) => {
      if (driverId === null || driverId === user.id || current === null) return;
      const known = current.driver_user_id === driverId || current.teammates.some((member) => member.id === driverId);
      if (known || resolvedDriverIds.has(driverId)) {
        if (inFlightDriverId === driverId) inFlightDriverId = null;
        return;
      }
      if (inFlightDriverId === driverId) return;
      if (retryDriverId === driverId && driverRetryCount >= 3) return;
      inFlightDriverId = driverId;
      loadOverview(driverId);
    },
  );
  const source: WorkroomSource = {
    workroomId: id,
    get taskId() {
      return overview()?.task_id ?? null;
    },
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
        taskId: overview()?.task_id ?? null,
        repo: overview()?.project_slug ?? "symmetry",
        reference: overview()?.reference ?? id.slice(0, 8),
        title: overview()?.title ?? "Workroom",
        hostHostname: overview()?.host_hostname ?? null,
        hostInstanceId: overview()?.host_instance_id ?? null,
        boundWorktreePath: overview()?.worktree_path ?? null,
        teammates: overview()?.teammates ?? [],
        ownedInstances: overview()?.owned_instances ?? [],
        relayTransfers: overview()?.relay_transfers ?? [],
        currentUserName: user.display_name,
        driverUserId: overview()?.driver_user_id ?? null,
        driverName: overview()?.driver_name ?? null,
        onRelayConsented: () => loadOverview(),
        onBound: () => loadOverview(),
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
