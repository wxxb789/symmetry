import { createRoot, flush } from "solid-js";
import { describe, expect, it, onTestFinished } from "vitest";
import type { ApiResult } from "./api.ts";
import type { PlanItem } from "./contract.ts";
import { createLiveWorkroom, type LiveWorkroomOptions, type RoomInbox } from "./live-workroom.ts";
import { stubDocument } from "../test-support/browser-globals.ts";
import { createNodeRoom, type TestRoom, type TestRoomOptions } from "../test-support/room.ts";
import { contract, message, snapshot, stateUpdate, uuid, WORKROOM_ID, type RoomOptions } from "../test-support/wire.ts";
import { FIXTURE_WRITER_RUN } from "../workroom/fixture-data.ts";

const APPROVAL = uuid(70);
const ITEM: PlanItem = { item_key: "lock", title: "Lock", state: "pending", ordinal: 0 };

const claim = (owner: string) => ({
  instance_id: uuid(1),
  worktree_id: uuid(2),
  owner_run_id: owner,
  active_switch_id: null,
  fenced_until_stop_of_run_id: null,
  lock_version: 1,
});

/** A live room at seq 0 whose driver is projected at revision 3 and whose writer run holds the worktree. */
async function liveRoom(options: TestRoomOptions = {}): Promise<TestRoom> {
  const test = createNodeRoom(options);
  await Promise.resolve();
  return test;
}

const project = (test: TestRoom, stateVersion: number, options: RoomOptions): void =>
  test.room.server.stateUpdated(stateUpdate({ stateVersion, ...options }));
/** Everything that left the browser, pushes and POSTs alike, in the order each list recorded it. */
const sends = ({ sent }: TestRoom) => [
  ...sent.pushes.map((push) => ({
    id: (push.payload["client_msg_id"] ?? push.payload["client_command_id"]) as string,
    payload: push.payload,
    lose: () => push.settle({ status: "timeout" }),
    reject: () => push.settle({ status: "error", reply: { error: "forbidden", retry: "never" } }),
  })),
  ...sent.posts.map((post) => ({
    id: post.body["client_command_id"] as string,
    payload: post.body,
    lose: () => post.respond({ ok: false, error: { kind: "network" } }),
    reject: () => post.respond({ ok: false, error: { kind: "http", status: 403, body: { error: "forbidden", retry: "never" }, retry: "never" } }),
  })),
];
const only = (test: TestRoom) => {
  const all = sends(test);
  expect(all).toHaveLength(1);
  const [first] = all;
  if (first === undefined) throw new Error("nothing was sent");
  return first;
};
const posted = async (test: TestRoom, result: ApiResult<unknown>): Promise<void> => {
  test.sent.posts.at(-1)?.respond(result);
  await Promise.resolve();
};

const driverReceipt = contract("run-driver-receipt", {
  replayed: false,
  driver_revision: 4,
  pausing: false,
  fenced_effects: [],
  abort_commands: [],
  event_seq: 12,
  event: null,
});
const switchReceipt = contract("task-switch-receipt", { switch_id: uuid(90), state: "pending", event: null, replayed: false, approval_events: [] });
const redactReceipt = contract("workroom-redact-receipt", { event: null, redaction_version: 1, replayed: false });

type Intent = (test: TestRoom) => void;

describe("routing and fences", () => {
  const task = /\/api\/v2\/tasks\/[0-9a-f-]+/.source;
  it.each<[string, Intent, RegExp, object]>([
    [
      "takeDriver",
      (test) => test.room.commands.takeDriver(),
      new RegExp(`^${task}/driver$`),
      { expected_driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", expected_driver_revision: 3 },
    ],
    [
      "pauseTakeover",
      (test) => test.room.commands.pauseTakeover(),
      new RegExp(`^${task}/pause-takeover$`),
      { expected_driver_revision: 3, expected_mode_generation: 1 },
    ],
    [
      "switchAgent",
      (test) => test.room.commands.switchAgent("omp"),
      new RegExp(`^${task}/switch$`),
      { from_run_id: FIXTURE_WRITER_RUN, to_agent_profile: "omp", expected_driver_revision: 3 },
    ],
    ["redactEvent", (test) => test.room.commands.redactEvent(7), new RegExp(`^/api/v2/workrooms/${WORKROOM_ID}/events/7/redact$`), { seq: 7 }],
  ])("%s is only POSTed, with its fences and command id", async (_name, intent, url, fences) => {
    const test = await liveRoom();
    intent(test);
    expect(test.sent.pushes).toEqual([]);
    const [post] = test.sent.posts;
    expect(post?.url).toMatch(url);
    expect(post?.body).toMatchObject(fences);
    expect(post?.body["client_command_id"]).toEqual(expect.any(String));
    if (post?.url.includes("/tasks/")) expect(post.url).toContain(post.body["task_id"] as string);
  });

  it.each<[string, Intent, object]>([
    ["post_message", (test) => void test.room.commands.postMessage("hello"), { body: "hello" }],
    ["approve_tool", (test) => test.room.commands.decideApproval(APPROVAL, "rejected"), { approval_request_id: APPROVAL, decision: "rejected" }],
    ["update_plan_item", (test) => test.room.commands.togglePlanItem(ITEM), { item_key: "lock", state: "done" }],
  ])("%s is only pushed on the channel", async (kind, intent, payload) => {
    const test = await liveRoom();
    intent(test);
    expect(test.sent.posts).toEqual([]);
    expect(test.sent.pushes).toMatchObject([{ event: kind, payload }]);
    expect(only(test).id).toEqual(expect.any(String));
  });

  it("omits expected_driver_user_id on a driverless room", async () => {
    const test = await liveRoom({ driver: { driver_user_id: null, driver_revision: 2, execution_mode: "interactive", mode_generation: 1 } });
    test.room.commands.takeDriver();
    expect(test.sent.posts[0]?.body).toMatchObject({ expected_driver_revision: 2 });
    expect(test.sent.posts[0]?.body).not.toHaveProperty("expected_driver_user_id");
  });

  it("sends no driver or switch command while the driver is unprojected", () => {
    const { room, sent } = createNodeRoom({ serve: "manual" });
    expect(room.commands.driverRevision()).toBeNull();
    room.commands.takeDriver();
    room.commands.pauseTakeover();
    room.commands.switchAgent("omp");
    expect(sent.posts).toEqual([]);
    expect(room.view.commands()).toEqual([]);
  });

  it("switches only from a run that holds the worktree", async () => {
    const test = await liveRoom();
    project(test, 2, { worktree_claim: null });
    test.room.commands.switchAgent("omp");
    expect(test.sent.posts).toEqual([]);
    expect(test.room.commands.driverRevision()).toBe(1);
  });
});

describe("one command per intent", () => {
  it.each<[string, Intent, Intent?]>([
    ["takeDriver", (test) => test.room.commands.takeDriver()],
    ["pauseTakeover", (test) => test.room.commands.pauseTakeover()],
    ["switchAgent", (test) => test.room.commands.switchAgent("omp"), (test) => test.room.commands.switchAgent("codex")],
    ["redactEvent", (test) => test.room.commands.redactEvent(3)],
    [
      "decideApproval",
      (test) => test.room.commands.decideApproval(APPROVAL, "approved"),
      (test) => test.room.commands.decideApproval(APPROVAL, "rejected"),
    ],
    [
      "togglePlanItem",
      (test) => test.room.commands.togglePlanItem(ITEM),
      (test) => test.room.commands.togglePlanItem({ ...ITEM, state: "done" }),
    ],
  ])("%s waits while pending, resends the original while unknown, and builds anew once settled", async (_name, intent, again = intent) => {
    const test = await liveRoom();
    intent(test);
    again(test);
    const first = only(test);

    first.lose();
    await Promise.resolve();
    project(test, 2, { worktree_claim: null });
    again(test);
    const [, resent] = sends(test);
    expect(resent?.payload).toEqual(first.payload);

    resent?.reject();
    await Promise.resolve();
    project(test, 3, {
      driver: { user_id: uuid(8), revision: 9, execution_mode: "interactive", mode_generation: 9 },
      worktree_claim: claim(uuid(9)),
    });
    again(test);
    expect(sends(test)).toHaveLength(3);
    const fresh = sends(test)[2];
    expect(fresh?.id).toEqual(expect.any(String));
    expect(fresh?.id).not.toBe(first.id);
    if ("expected_driver_revision" in first.payload) expect(fresh?.payload["expected_driver_revision"]).toBe(9);
  });

  it("treats an unknown pause_takeover as the takeover to resend, but not an unknown take_driver as a pause", async () => {
    const test = await liveRoom();
    test.room.commands.pauseTakeover();
    sends(test)[0]?.lose();
    await Promise.resolve();
    test.room.commands.takeDriver();
    expect(test.sent.posts.map((post) => post.url.split("/").at(-1))).toEqual(["pause-takeover", "pause-takeover"]);
    expect(test.room.commands.takeover()?.kind).toBe("pause_takeover");

    const other = await liveRoom();
    other.room.commands.takeDriver();
    sends(other)[0]?.lose();
    await Promise.resolve();
    other.room.commands.pauseTakeover();
    expect(other.sent.posts.map((post) => post.url.split("/").at(-1))).toEqual(["driver", "pause-takeover"]);
  });

  it.each<[string, (test: TestRoom, target: number) => void, (test: TestRoom, target: number) => unknown]>([
    ["redaction seq", (test, n) => test.room.commands.redactEvent(n), (test, n) => test.room.commands.redaction(n)],
    ["approval", (test, n) => test.room.commands.decideApproval(uuid(n), "approved"), (test, n) => test.room.commands.approval(uuid(n))],
    [
      "plan item",
      (test, n) => test.room.commands.togglePlanItem({ ...ITEM, item_key: `k${String(n)}` }),
      (test, n) => test.room.commands.planItem(`k${String(n)}`),
    ],
  ])("deduplicates per %s and looks up only the unresolved command of that target", async (_name, intent, lookup) => {
    const test = await liveRoom();
    intent(test, 1);
    intent(test, 2);
    expect(sends(test)).toHaveLength(2);
    const [one, two] = sends(test);
    expect(two?.id).toEqual(expect.any(String));
    expect(two?.id).not.toBe(one?.id);
    expect(lookup(test, 2)).toMatchObject({ clientMsgId: two?.id, status: "pending" });
    expect(lookup(test, 1)).toMatchObject({ clientMsgId: one?.id, status: "pending" });
    one?.lose();
    await Promise.resolve();
    expect(lookup(test, 1)).toMatchObject({ status: "unknown" });
    two?.reject();
    await Promise.resolve();
    expect(lookup(test, 2)).toBeUndefined();
  });

  it("retries only an unknown command", async () => {
    const test = await liveRoom();
    const id = test.room.commands.postMessage("hi");
    test.room.commands.retry(id);
    test.room.commands.retry("no-such-command");
    expect(test.sent.pushes).toHaveLength(1);
    test.sent.pushes[0]?.settle({ status: "timeout" });
    test.room.commands.retry(id);
    expect(test.sent.pushes[1]?.payload).toEqual(test.sent.pushes[0]?.payload);
    test.sent.pushes[1]?.settle({ status: "error", reply: { error: "forbidden", retry: "never" } });
    test.room.commands.retry(id);
    test.sent.pushes[1]?.settle({ status: "ok", reply: contract("workroom-mutation-ack", { seq: 1, client_msg_id: id, replayed: false }) });
    expect(test.sent.pushes).toHaveLength(2);
    expect(test.room.commands.command(id)?.status).toBe("rejected");
  });

  it("restores an earlier mount's message as unknown under its id, settled by the replayed event", async () => {
    const test = await liveRoom();
    test.room.commands.restoreMessage("earlier-1", "hi");
    expect(test.sent.pushes).toEqual([]);
    expect(test.room.commands.command("earlier-1")).toMatchObject({ status: "unknown", body: "hi" });
    test.room.server.frame(message(1, "hi", { client_msg_id: "earlier-1" }));
    expect(test.room.commands.command("earlier-1")).toMatchObject({ status: "synced", seq: 1 });
    expect(test.room.commands.latest("post_message")?.clientMsgId).toBe("earlier-1");
  });
});

const httpError = (body: unknown): ApiResult<never> => ({ ok: false, error: { kind: "http", status: 409, body, retry: null } });

describe("outcomes", () => {
  it("stays pending until the HTTP receipt, which settles the command and grants no state", async () => {
    const test = await liveRoom();
    test.room.commands.takeDriver();
    expect(test.room.commands.latest("take_driver")?.status).toBe("pending");
    const driver = test.room.view.driver();
    await posted(test, { ok: true, data: driverReceipt });
    expect(test.room.commands.latest("take_driver")).toMatchObject({ status: "synced", seq: 12 });
    expect(test.room.view.driver()).toBe(driver);

    test.room.commands.switchAgent("omp");
    await posted(test, { ok: true, data: switchReceipt });
    expect(test.room.commands.latest("switch_agent")).toMatchObject({ status: "synced", switchId: switchReceipt.switch_id });
    expect(test.room.view.switchProgress().size).toBe(0);
  });

  it("pulls a snapshot that removes the body once a redaction receipt raises the version", async () => {
    const test = createNodeRoom({ serve: "manual" });
    const { room, sent } = test;
    room.server.joined(snapshot({ roomSeq: 1, events: [message(1, "leaked secret")] }));
    room.commands.redactEvent(1);
    await posted(test, { ok: true, data: redactReceipt });
    expect(sent.snapshotPulls).toBe(1);
    expect(room.view.keys()).toEqual([]);
    expect(room.commands.latest("redact_event")?.status).toBe("synced");
  });

  it("syncs a command from the echo of its client_msg_id, and from a matching channel reply", async () => {
    const test = await liveRoom();
    const echoed = test.room.commands.postMessage("one");
    test.room.server.frame(message(1, "one", { client_msg_id: echoed }));
    test.sent.pushes[0]?.settle({ status: "timeout" });
    expect(test.room.commands.command(echoed)).toMatchObject({ status: "synced", seq: 1 });

    const acked = test.room.commands.postMessage("two");
    const reply = contract("workroom-mutation-ack", { seq: 2, client_msg_id: acked, replayed: false });
    test.sent.pushes.at(-1)?.settle({ status: "ok", reply });
    expect(test.room.commands.command(acked)).toMatchObject({ status: "synced", seq: 2 });

    test.room.commands.decideApproval(APPROVAL, "approved");
    test.sent.pushes.at(-1)?.settle({
      status: "ok",
      reply: contract("workroom-approval-reply", { replayed: false, approval_id: APPROVAL, status: "approved", event: null }),
    });
    expect(test.room.commands.latest("approve_tool")?.status).toBe("synced");

    test.room.commands.togglePlanItem(ITEM);
    test.sent.pushes.at(-1)?.settle({ status: "ok", reply: contract("workroom-plan-reply", { replayed: false, event_seq: 3, plan: [] }) });
    expect(test.room.commands.latest("update_plan_item")).toMatchObject({ status: "synced", seq: 3 });
  });

  it.each<[string, Intent, unknown]>([
    [
      "another client_msg_id",
      (test) => void test.room.commands.postMessage("hi"),
      contract("workroom-mutation-ack", { seq: 1, client_msg_id: "someone-else", replayed: false }),
    ],
    [
      "another approval_id",
      (test) => test.room.commands.decideApproval(APPROVAL, "approved"),
      contract("workroom-approval-reply", { replayed: false, approval_id: uuid(71), status: "approved", event: null }),
    ],
    ["an undecodable body", (test) => void test.room.commands.postMessage("hi"), { seq: "one" }],
  ])("marks a push answered with %s unknown", async (_name, intent, reply) => {
    const test = await liveRoom();
    intent(test);
    test.sent.pushes[0]?.settle({ status: "ok", reply });
    expect(test.room.view.commands()[0]?.status).toBe("unknown");
  });

  it.each<[string, ApiResult<unknown> | Error, string, string | null]>([
    ["a typed wire error", httpError({ error: "driver_revision_mismatch", retry: "after_refresh" }), "rejected", "driver_revision_mismatch"],
    ["a bare catalog code", httpError({ error: "forbidden" }), "rejected", "forbidden"],
    ["an HTTP error outside the catalog", httpError({ message: "bad gateway" }), "unknown", null],
    ["a network failure", { ok: false, error: { kind: "network" } }, "unknown", null],
    ["an undecodable reply", { ok: false, error: { kind: "wire", error: { code: "schema", path: "", message: "" } as never } }, "unknown", null],
    ["a thrown transport error", new Error("boom"), "unknown", null],
  ])("classifies a POST ending in %s", async (_name, outcome, status, reason) => {
    const test = await liveRoom();
    test.room.commands.takeDriver();
    if (outcome instanceof Error) test.sent.posts[0]?.fail(outcome);
    else test.sent.posts[0]?.respond(outcome);
    await expect.poll(() => test.room.commands.takeover()?.status, { interval: 1 }).toBe(status);
    expect(test.room.commands.takeover()?.reason).toBe(reason);
  });

  it("ignores a POST the transport reports as abandoned", async () => {
    const test = await liveRoom();
    test.room.commands.takeDriver();
    test.sent.posts[0]?.respond(null);
    await Promise.resolve();
    expect(test.room.commands.takeover()?.status).toBe("pending");
  });

  it.each<[string, Intent, string]>([
    ["a non-positive redaction seq", (test) => test.room.commands.redactEvent(0), "invalid_param"],
    ["an unsafe redaction seq", (test) => test.room.commands.redactEvent(2 ** 53), "invalid_param"],
    ["an empty message", (test) => void test.room.commands.postMessage(""), "invalid_request"],
    ["an approval id that is no UUID", (test) => test.room.commands.decideApproval("nope", "approved"), "invalid_request"],
    ["an empty target profile", (test) => test.room.commands.switchAgent(""), "invalid_request"],
  ])("refuses %s locally", async (_name, intent, reason) => {
    const test = await liveRoom();
    intent(test);
    expect(sends(test)).toEqual([]);
    expect(test.room.view.commands()).toMatchObject([{ status: "rejected", reason }]);
  });

  it("refuses driver and switch commands locally while the task is unknown", () => {
    let pushedOrPosted = 0;
    let inbox!: RoomInbox;
    stubDocument();
    const options: LiveWorkroomOptions = {
      workroomId: WORKROOM_ID,
      scheduleFrame: () => undefined,
      transport: (reports) => {
        inbox = reports;
        return {
          open: () => reports.rejoin(),
          join: () => undefined,
          pullSnapshot: () => undefined,
          history: () => Promise.resolve(null),
          post: () => Promise.resolve(((pushedOrPosted += 1), null)),
          push: () => void (pushedOrPosted += 1),
          close: () => undefined,
        };
      },
    };
    const room = createRoot((dispose) => {
      onTestFinished(dispose);
      return createLiveWorkroom(options);
    });
    inbox.joined(snapshot({ worktree_claim: claim(FIXTURE_WRITER_RUN) }));
    room.commands.takeDriver();
    room.commands.pauseTakeover();
    room.commands.switchAgent("omp");
    flush();
    expect(room.view.commands().map((command) => command.reason)).toEqual(["invalid_param", "invalid_param", "invalid_param"]);
    expect(pushedOrPosted).toBe(0);
  });
});
