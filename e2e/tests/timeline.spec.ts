import type { Page } from "playwright";
import { check } from "../assert.ts";
import type { E2eStack } from "../stack.ts";
import { pollUntil } from "../poll.ts";
import { postMessagesOverChannel } from "./channel.ts";
import { fetchEvents, mutate, type BrowserSession } from "./session.ts";

const SEED_COUNT = 320;
const SEED_PREFIX = "[discuss] seeded timeline event";
const TAIL_BODY = "[discuss] tail probe while reading history";
const TIMELINE = 'div[role="log"][aria-label="Workroom timeline"]';

function scrollTop(page: Page): Promise<number> {
  return page.evaluate((selector) => {
    const element = document.querySelector(selector);
    if (!(element instanceof HTMLElement)) throw new Error("the workroom timeline is not mounted");
    return element.scrollTop;
  }, TIMELINE);
}

/** J5: 320 real channel messages exercise the virtualizer, history paging, and live quarantine. */
export async function journeyTimelineAndRedaction(
  stack: E2eStack,
  alice: BrowserSession,
  bob: BrowserSession,
  workroomId: string,
): Promise<void> {
  const bodies = Array.from({ length: SEED_COUNT }, (_, index) => `${SEED_PREFIX} ${String(index + 1)}`);
  const seqs = await postMessagesOverChannel(alice.page, workroomId, bodies);
  const latestSeedSeq = seqs.at(-1);
  const latestSeedBody = bodies.at(-1);
  check(latestSeedSeq !== undefined && latestSeedBody !== undefined, "the seeded burst returned no last message");

  const aliceTimeline = alice.page.getByRole("log", { name: "Workroom timeline" });
  const bobTimeline = bob.page.getByRole("log", { name: "Workroom timeline" });
  await aliceTimeline.getByText(latestSeedBody).waitFor({ timeout: 60_000 });
  await bobTimeline.getByText(latestSeedBody).waitFor({ timeout: 60_000 });

  const page = await fetchEvents(alice, stack, workroomId, { limit: 500 });
  const total = page.events.length;
  check(total >= SEED_COUNT, `the room holds ${String(total)} events, want at least ${String(SEED_COUNT)}`);
  const uniqueSeqs = new Set(page.events.map((event) => event.seq));
  check(uniqueSeqs.size === page.events.length, "the room event page contains duplicate seq values");
  check(page.events.every((event) => event.seq >= 1), "the room event page contains a non-positive seq");

  await alice.page.evaluate((selector) => {
    const element = document.querySelector(selector);
    if (!(element instanceof HTMLElement)) throw new Error("the workroom timeline is not mounted");
    element.scrollTop = 0;
  }, TIMELINE);
  const jump = alice.page.getByRole("button", { name: "Jump to latest" });
  await jump.waitFor();

  const mounted = await pollUntil({
    what: "the virtualizer to mount a bounded window while scrolled to the top",
    timeoutMs: 20_000,
    intervalMs: 100,
    probe: async () => {
      const count = await alice.page.locator("[data-row-key]").count();
      return count > 0 && count * 3 < total ? count : null;
    },
  });
  check(mounted <= 80, `the virtualized timeline mounted ${String(mounted)} rows for ${String(total)} events`);

  const [tailSeq] = await postMessagesOverChannel(alice.page, workroomId, [TAIL_BODY]);
  check(tailSeq !== undefined && tailSeq > latestSeedSeq, "the tail probe did not append after the seeded burst");
  await jump.waitFor();
  await jump.click();
  await aliceTimeline.getByText(TAIL_BODY).waitFor();
  await pollUntil({
    what: "the timeline to snap to the live tail",
    timeoutMs: 20_000,
    intervalMs: 100,
    probe: async () => ((await scrollTop(alice.page)) > 0 ? true : null),
  });
  await alice.page.getByRole("radio", { name: "Trace", exact: true }).click();
  await aliceTimeline.getByText(`seq #${String(tailSeq)}`).waitFor();
  await bob.page.evaluate((selector) => {
    const element = document.querySelector(selector);
    if (!(element instanceof HTMLElement)) throw new Error("the workroom timeline is not mounted");
    element.scrollTop = element.scrollHeight;
  }, TIMELINE);

  const before = await fetchEvents(bob, stack, workroomId, { after_seq: latestSeedSeq - 1, limit: 1 });
  const target = before.events.find((event) => event.seq === latestSeedSeq);
  check(target !== undefined, `the seeded message at seq ${String(latestSeedSeq)} is missing from the durable log`);
  const redacted = await mutate(bob, stack, `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events/${String(latestSeedSeq)}/redact`, {
    reason: "e2e live redaction",
  });
  check(redacted.status === 200, `redacting seq ${String(latestSeedSeq)} answered ${String(redacted.status)}: ${JSON.stringify(redacted.body)}`);

  const after = await fetchEvents(bob, stack, workroomId, { after_seq: latestSeedSeq, limit: 10 });
  check(
    after.redactionVersion === before.redactionVersion + 1,
    `redaction_version is ${String(after.redactionVersion)}, want ${String(before.redactionVersion + 1)}`,
  );
  const redactionEvent = after.events.find(
    (event) => event.kind === "redaction_applied" && event.payload["target_event_id"] === target.id,
  );
  check(redactionEvent !== undefined, "the durable redaction_applied event names no target event id");

  for (const session of [alice, bob]) {
    await session.page.getByText(`Content quarantined · seq ${String(latestSeedSeq)}`).waitFor();
    await session.page.getByText("A message was redacted by an administrator.").waitFor();
    const dom = await session.page.content();
    check(!dom.includes(latestSeedBody), `the redacted body stayed in ${session.name}'s DOM`);
  }
}
