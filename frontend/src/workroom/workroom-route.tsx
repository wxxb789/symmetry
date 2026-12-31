import type { JSX } from "@solidjs/web";
import { useParams } from "@solidjs/router";
import { createEffect, createSignal, onSettled, Show, untrack, useContext } from "solid-js";
import { fetchWorkroomOverview } from "../lib/portal-api.ts";
import type { WorkroomOverview } from "../lib/contract.ts";
import { connectWorkroom } from "../lib/workroom-socket.ts";
import { SessionContext } from "../shell/session.tsx";
import { WorkroomPage } from "./workroom-page.tsx";

function WorkroomForId(props: { readonly id: string }): JSX.Element {
  const user = useContext(SessionContext);
  const id = untrack(() => props.id);
  const [overview, setOverview] = createSignal<WorkroomOverview | null>(null);
  const room = connectWorkroom(id, { taskId: () => overview()?.task_id ?? null });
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
      room.dispose();
    };
  });
  createEffect(
    () => ({
      driverId: room.view.driver()?.driver_user_id ?? null,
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
  return (
    <WorkroomPage
      room={room}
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
      {(id) => <WorkroomForId id={id} />}
    </Show>
  );
}
