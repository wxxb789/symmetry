import { cleanup, render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import "../styles/app.css";
import type { CommandKind } from "../lib/workroom-channel.ts";
import type { DriverState } from "../lib/wire-schemas.ts";
import { FIXTURE_WORKROOM, fixtureEventId } from "./fixture-data.ts";
import { createFixtureSource } from "./fixture-source.ts";
import { FIXTURE_USER, FixtureWorkroom } from "./fixture-workroom.tsx";
import type { WorkroomSource } from "./source.ts";

afterEach(() => {
  cleanup();
  localStorage.clear();
});

async function settle(ms = 300): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

interface Sent {
  readonly kind: CommandKind;
  readonly payload: Record<string, unknown>;
  readonly id: string;
}

/** A fixture room whose sends are recorded and never receive a receipt (the ACK is lost). */
function mountRoom(driver: DriverState): { source: () => WorkroomSource; sends: Sent[] } {
  let source: WorkroomSource | undefined;
  const sends: Sent[] = [];
  render(() => (
    <FixtureWorkroom
      source={() => {
        const fixture = createFixtureSource({ cutSeq: 40, windowSize: 40, driver });
        source = {
          ...fixture,
          send: (kind, payload, clientMsgId) => {
            const id = fixture.send(kind, payload, clientMsgId);
            sends.push({ kind, payload, id });
            return id;
          },
        };
        return source;
      }}
    />
  ));
  return {
    source: () => {
      if (source === undefined) throw new Error("fixture source not created");
      return source;
    },
    sends,
  };
}

const button = (label: string): HTMLButtonElement | undefined =>
  [...document.querySelectorAll<HTMLButtonElement>("button")].find((candidate) => candidate.textContent.trim() === label);

/** A committed driver change the client learns of without the command's own receipt (e.g. replay after a reconnect). */
function driverChanged(source: WorkroomSource, next: DriverState): void {
  const seq = source.channel.roomSeq + 1;
  source.channel.receiveFrame({
    schema_version: "symmetry.v2.room_event",
    workroom_id: FIXTURE_WORKROOM,
    seq,
    id: fixtureEventId(seq),
    kind: "driver_changed",
    author_kind: "system",
    occurred_at: "2026-12-10T10:00:00Z",
    payload: {
      previous_driver_user_id: null,
      driver_user_id: next.driver_user_id ?? FIXTURE_USER.id,
      driver_revision: next.driver_revision,
      mode_generation: next.mode_generation,
      execution_mode: next.execution_mode,
      reason: "takeover",
    },
  });
  source.view.sync();
}

describe("uncertain commands", () => {
  it("keeps Retry takeover reachable after the room has already left automation, and retries under the same id", async () => {
    await page.viewport(1600, 1000);
    const auto: DriverState = { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 3, execution_mode: "gdd", mode_generation: 1 };
    const { source, sends } = mountRoom(auto);
    await settle(600);
    button("Pause & Take Over")?.click();
    flush();
    const [pause] = sends;
    if (pause === undefined) throw new Error("pause not sent");
    source().channel.commandTimedOut(pause.id);
    driverChanged(source(), { driver_user_id: FIXTURE_USER.id, driver_revision: 4, execution_mode: "interactive", mode_generation: 2 });
    await settle();
    expect(document.querySelector('[aria-label="Execution mode: Co-working"]')).not.toBeNull();
    expect(document.body.textContent).toContain("No reply from Control");
    const retry = button("Retry takeover");
    expect(retry).toBeDefined();
    retry?.click();
    flush();
    expect(sends.at(-1)).toMatchObject({ kind: "pause_takeover", id: pause.id, payload: pause.payload });
    expect(source().channel.commands.get(pause.id)?.status).toBe("pending");
  });

  it("keeps Take Driver's retry visible when a snapshot already shows this user driving", async () => {
    await page.viewport(1600, 1000);
    const co: DriverState = { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 3, execution_mode: "interactive", mode_generation: 1 };
    const { source, sends } = mountRoom(co);
    await settle(600);
    const tab = [...document.querySelectorAll<HTMLElement>('[role="tab"]')].find((el) => el.textContent.startsWith("Participants"));
    tab?.click();
    await settle();
    button("Take Driver")?.click();
    flush();
    const [take] = sends;
    if (take === undefined) throw new Error("take_driver not sent");
    source().channel.commandTimedOut(take.id);
    driverChanged(source(), { ...co, driver_user_id: FIXTURE_USER.id, driver_revision: 4 });
    await settle();
    const retry = button("Retry takeover");
    expect(retry).toBeDefined();
    retry?.click();
    flush();
    expect(sends.at(-1)).toMatchObject({ kind: "take_driver", id: take.id, payload: take.payload });
  });

  it("restores a posted draft's client_msg_id after the room is left before its receipt, instead of minting a new one", async () => {
    await page.viewport(1600, 1000);
    const co: DriverState = { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 3, execution_mode: "interactive", mode_generation: 1 };
    const first = mountRoom(co);
    await settle(600);
    const field = document.querySelector("textarea");
    if (field === null) throw new Error("composer missing");
    await userEvent.type(field, "ship it");
    document.querySelector<HTMLButtonElement>('button[type="submit"]')?.click();
    flush();
    const [posted] = first.sends;
    if (posted === undefined) throw new Error("message not sent");
    expect(first.source().channel.commands.get(posted.id)?.status).toBe("pending");
    // Leave the room before any receipt, then open it again.
    cleanup();

    const second = mountRoom(co);
    await settle(600);
    expect(second.source().channel.commands.get(posted.id)).toMatchObject({ status: "unknown", body: "ship it" });
    const reopened = document.querySelector("textarea");
    expect(reopened?.value).toBe("ship it");
    expect(reopened?.readOnly).toBe(true);
    const submit = document.querySelector<HTMLButtonElement>('button[type="submit"]');
    expect(submit?.textContent).toContain("Retry send");
    submit?.click();
    flush();
    expect(second.sends).toEqual([{ kind: "post_message", payload: { body: "ship it" }, id: posted.id }]);

    // The replayed event carrying that id settles it: the draft clears and the stored identity with it.
    second.source().channel.receiveFrame({
      schema_version: "symmetry.v2.room_event",
      workroom_id: FIXTURE_WORKROOM,
      seq: 41,
      id: fixtureEventId(41),
      kind: "message",
      author_kind: "user",
      author_user_id: FIXTURE_USER.id,
      client_msg_id: posted.id,
      occurred_at: "2026-12-10T10:00:00Z",
      payload: { body: "ship it" },
    });
    second.source().view.sync();
    await settle();
    expect(document.querySelector("textarea")?.value).toBe("");
    expect(localStorage.getItem(`symmetry:draft-in-flight:${second.source().workroomId}`)).toBeNull();
  });
});
