import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import type { OwnedInstanceSummary } from "../lib/contract.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { workroomOverview } from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { createTestRoom } from "../test-support/room.ts";
import { TASK_ID, USER, uuid } from "../test-support/wire.ts";
import { BindWorktreeDialog } from "./dialogs.tsx";
import { WorkroomPage } from "./workroom-page.tsx";

const instance = (n: number, hostname: string, paths: string[]): OwnedInstanceSummary => ({
  instance_id: uuid(n),
  hostname,
  os: "linux",
  arch: "amd64",
  worktrees: paths.map((display_path, index) => ({
    worktree_id: uuid(n + 10 + index),
    local_worktree_id: (n + index).toString(16).padStart(64, "0"),
    display_path,
    reported_at: null,
  })),
});
const INSTANCES = [instance(20, "devbox", ["/src/a", "/src/b"]), instance(40, "laptop", ["/src/c"]), instance(60, "empty", [])];
const BIND_URL = `POST /api/v2/tasks/${TASK_ID}/bind`;
const receipt = (body: { instance_id: string; local_worktree_id: string }) => ({
  task_id: TASK_ID,
  host_instance_id: body.instance_id,
  worktree_id: uuid(99),
  local_worktree_id: body.local_worktree_id,
  driver_revision: 2,
  replayed: false,
});

const submit = () => page.getByRole("button", { name: "Bind Selected Worktree" });
const open = () => page.getByRole("button", { name: "Bind Worktree", exact: true }).click();
const options = (label: string): string[] =>
  [...document.querySelectorAll<HTMLOptionElement>(`select[aria-label="${label}"] option`)].map((option) => option.textContent);

it("binds one of the user's worktrees from the workroom header, which then names the host", async () => {
  const onBound = vi.fn();
  const http = stubFetch({ [BIND_URL]: (call) => json(receipt(call.body as never)) });
  const { room } = createTestRoom({ cutSeq: 3, driver: { driver_user_id: USER.id, driver_revision: 7, execution_mode: "interactive", mode_generation: 1 } });
  const [overview, setOverview] = createSignal(workroomOverview({ owned_instances: INSTANCES }));
  renderAtRoute(
    "/portal/workrooms/w",
    () => (
      <WorkroomPage
        room={room}
        userId={USER.id}
        meta={{
          taskId: TASK_ID,
          repo: "symmetry",
          reference: "SYM-1",
          title: "Lock",
          ownedInstances: overview().owned_instances,
          hostInstanceId: overview().host_instance_id,
          hostHostname: overview().host_hostname,
          boundWorktreePath: overview().worktree_path,
          onBound: () => {
            onBound();
            setOverview(workroomOverview({ host_instance_id: uuid(20), host_hostname: "devbox", worktree_path: "/src/b" }));
          },
        }}
      />
    ),
    { shell: true },
  );
  await open();
  // Only instances that have a registered worktree are offered, with that instance's own worktrees.
  expect(options("Enrolled instance")).toEqual(["devbox (2 worktrees)", "laptop (1 worktree)"]);
  expect(options("Registered worktree")).toEqual(["/src/a", "/src/b"]);
  await userEvent.selectOptions(page.getByLabelText("Registered worktree"), "/src/b");
  await submit().click();

  await expect.poll(() => onBound.mock.calls.length).toBe(1);
  await expect.element(page.getByText("devbox", { exact: true })).toBeInTheDocument();
  expect(document.body.textContent).toContain("/src/b");
  expect(page.getByRole("button", { name: "Bind Worktree", exact: true }).query()).toBeNull();
  expect(http.calls.map((call) => call.body)).toEqual([
    {
      instance_id: uuid(20),
      local_worktree_id: INSTANCES[0]?.worktrees[1]?.local_worktree_id,
      expected_driver_revision: 7,
      client_command_id: expect.stringMatching(/^[0-9a-f]{8}-[0-9a-f]{4}-7/) as unknown,
    },
  ]);
});

async function failThenResubmit(status: number | "lost", change: () => Promise<void> = async () => {}) {
  const http = stubFetch({
    [BIND_URL]: () => (status === "lost" ? Promise.reject(new TypeError("network")) : json({ error: "nope" }, status)),
  });
  const [revision, setRevision] = createSignal(3);
  render(() => <BindWorktreeDialog taskId={TASK_ID} driverRevision={revision()} isDriver ownedInstances={INSTANCES} />);
  await open();
  await submit().click();
  await expect.element(page.getByRole("alert")).toBeVisible();
  setRevision(4);
  flush();
  await change();
  await submit().click();
  await expect.poll(() => http.calls.length).toBe(2);
  return http.calls.map((call) => call.body as Record<string, unknown>);
}

describe("Bind Selected Worktree", () => {
  it.each([
    { name: "a non-driver, with the reason", isDriver: false, driverRevision: 1, reason: "Only the current task driver can bind a worktree." },
    { name: "an unknown driver revision", isDriver: true, driverRevision: null, reason: null },
  ])("is disabled for $name", async ({ isDriver, driverRevision, reason }) => {
    render(() => <BindWorktreeDialog taskId={TASK_ID} driverRevision={driverRevision} isDriver={isDriver} ownedInstances={INSTANCES} />);
    await open();
    await expect.element(submit()).toBeDisabled();
    if (reason !== null) await expect.element(page.getByText(reason)).toBeVisible();
  });


  it.each(["lost", 503] as const)("resends the identical command after a %s response, even if the revision advanced", async (status) => {
    const [first, second] = await failThenResubmit(status);
    expect(second).toEqual(first);
  });

  it.each([
    { name: "a definitive 409", status: 409, change: async () => {} },
    { name: "another worktree selection", status: 503, change: () => userEvent.selectOptions(page.getByLabelText("Registered worktree"), "/src/b") },
  ])("builds a new command after $name", async ({ status, change }) => {
    const [first, second] = await failThenResubmit(status, change);
    expect(second?.["client_command_id"]).not.toBe(first?.["client_command_id"]);
    expect(second?.["expected_driver_revision"]).toBe(4);
  });
});
