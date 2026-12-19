import type { Browser } from "playwright";
import { check } from "../assert.ts";
import { REPLY_MARKER } from "../config.ts";
import type { E2eStack } from "../stack.ts";
import { PROTOCOL_VERSION } from "./protocol.ts";
import {
  openSession,
  parseJsonRecord,
  roomOverview,
  sessionAuth,
  signIn,
  type BrowserSession,
} from "./session.ts";

export interface CollaborationResult {
  readonly bob: BrowserSession;
  readonly aliceUserId: string;
  readonly bobUserId: string;
}

/** J4: a second real browser joins the same room and takes the driver seat through the CAS. */
export async function journeyDriverHandoff(
  stack: E2eStack,
  browser: Browser,
  alice: BrowserSession,
  sessions: BrowserSession[],
  workroomId: string,
): Promise<CollaborationResult> {
  const bob = await openSession(stack, browser, "bob");
  sessions.push(bob);
  await signIn(stack, bob, "bob");

  const aliceAuth = await sessionAuth(alice, stack);
  const bobAuth = await sessionAuth(bob, stack);
  check(bobAuth.userId !== aliceAuth.userId, "Bob and Alice resolved to the same Control user");

  const roomUrl = `${stack.origin}/portal/workrooms/${encodeURIComponent(workroomId)}`;
  await bob.page.goto(roomUrl);
  const bobTimeline = bob.page.getByRole("log", { name: "Workroom timeline" });
  await bobTimeline.getByText("Run the deterministic approval turn.").waitFor();
  await bobTimeline.getByText(REPLY_MARKER).waitFor();

  const aliceTimeline = alice.page.getByRole("log", { name: "Workroom timeline" });
  await alice.page.getByRole("tab", { name: /Participants/ }).click();
  await bob.page.getByRole("tab", { name: /Participants/ }).click();
  await alice.page.getByText(`${aliceAuth.displayName} · rev 1`).waitFor();
  await bob.page.getByText(`${aliceAuth.displayName} · rev 1`).waitFor();

  await bob.page.getByRole("button", { name: "Take Driver" }).click();
  await aliceTimeline.getByText("Driver changed · revision 2").waitFor();
  await bobTimeline.getByText("Driver changed · revision 2").waitFor();
  await alice.page.getByText(`${bobAuth.displayName} · rev 2`).waitFor();
  await bob.page.getByText(`${bobAuth.displayName} · rev 2`).waitFor();

  const overview = await roomOverview(alice, stack, workroomId);
  check(overview.driverUserId === bobAuth.userId, `the driver seat holds ${String(overview.driverUserId)}, want Bob ${bobAuth.userId}`);
  check(overview.driverRevision === 2, `the driver revision is ${String(overview.driverRevision)}, want 2`);
  check(overview.driverName === "Bob Example", `the driver name is ${String(overview.driverName)}, want Bob Example`);

  const stale = await alice.page.request.post(`${stack.origin}/api/v2/tasks/${encodeURIComponent(overview.taskId)}/driver`, {
    headers: {
      origin: stack.origin,
      "x-symmetry-csrf": aliceAuth.csrfToken,
      "x-symmetry-protocol-version": PROTOCOL_VERSION,
      "content-type": "application/json",
    },
    data: { expected_driver_user_id: aliceAuth.userId, expected_driver_revision: 1, client_command_id: crypto.randomUUID() },
  });
  check(stale.status() === 409, `a stale take_driver CAS answered ${String(stale.status())}, want 409`);
  check(parseJsonRecord(await stale.text())["error"] === "driver_revision_mismatch", "the stale CAS was not rejected as driver_revision_mismatch");

  const afterStale = await roomOverview(alice, stack, workroomId);
  check(afterStale.driverUserId === bobAuth.userId, "the stale CAS corrupted the driver identity");
  check(afterStale.driverRevision === 2, `the stale CAS changed the driver revision to ${String(afterStale.driverRevision)}`);
  await alice.page.getByText(`${bobAuth.displayName} · rev 2`).waitFor();
  await bob.page.getByText(`${bobAuth.displayName} · rev 2`).waitFor();

  return { bob, aliceUserId: aliceAuth.userId, bobUserId: bobAuth.userId };
}
