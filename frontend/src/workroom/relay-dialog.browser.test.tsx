import { render } from "@solidjs/testing-library";
import { describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import type { RelayTransferPreview } from "../lib/contract.ts";
import { json, stubFetch } from "../test-support/http.ts";
import { createTestRoom } from "../test-support/room.ts";
import { uuid, WORKROOM_ID } from "../test-support/wire.ts";
import { RelayDialog } from "./dialogs.tsx";

const transfer = (entries: RelayTransferPreview["manifest"]["entries"]): RelayTransferPreview => ({
  transfer_id: uuid(70),
  candidate_oid: "c".repeat(40),
  file_manifest_sha256: "d".repeat(64),
  manifest: { entries, total_bytes: entries.reduce((sum, entry) => sum + entry.size, 0) },
  excluded_paths: [],
  target_instance_id: uuid(71),
  target_hostname: "laptop",
  target_owner_user_id: uuid(72),
  target_owner_name: "Bob",
  state: "staged",
  expires_at: null,
});

async function open(transfers: RelayTransferPreview[] = []) {
  const { room } = createTestRoom({ cutSeq: 1 });
  render(() => (
    <RelayDialog room={room} hostHostname="devbox" teammates={[{ id: uuid(72), display_name: "Bob", email: null }]} transfers={transfers} isDriver />
  ));
  await page.getByRole("button", { name: "Relay", exact: true }).click();
}

describe("snapshot consent", () => {
  it.each([
    { name: "a manifest", entries: [{ path: "src/lock.go", mode: "100644" as const, blob_oid: "e".repeat(40), size: 2048 }], shown: ["src/lock.go", "2.0 KiB"] },
    { name: "an empty manifest", entries: [], shown: ["0 files (empty worktree delta, 0 B)"] },
  ])("shows $name and its bound destination, and consents to exactly that tuple", async ({ entries, shown }) => {
    const candidate = transfer(entries);
    const http = stubFetch({
      [`POST /api/v2/relay-transfers/${candidate.transfer_id}/consent`]: { transfer_id: candidate.transfer_id, state: "consented", replayed: false },
    });
    await open([candidate]);
    const dialog = page.getByRole("dialog").element();
    for (const text of [...shown, `laptop (${candidate.target_instance_id.slice(0, 8)})`, "Bob"]) expect(dialog.textContent).toContain(text);
    // The only selector is the in-place teammate invite: the destination is fixed by staging.
    expect([...dialog.querySelectorAll("select")].map((select) => select.getAttribute("aria-label"))).toEqual(["Teammate to invite"]);

    await page.getByRole("button", { name: "Record Consent" }).click();
    await expect.element(page.getByRole("status")).toMatchTextContent("Consent recorded");
    expect(http.calls.map((call) => call.body)).toEqual([
      { candidate_oid: candidate.candidate_oid, file_manifest_sha256: candidate.file_manifest_sha256, target_instance_id: candidate.target_instance_id },
    ]);
  });
});

describe("in-place invite", () => {
  const receipt = { workroom_id: WORKROOM_ID, event_seq: 9, invited_user_id: uuid(72), invited_display_name: "Bob", state: "invited", driver_transferred: false, replayed: false };

  it.each([
    { outcome: "a transport failure", first: () => Promise.reject(new TypeError("network")), button: "Retry Invite", sameId: true },
    { outcome: "a 503", first: () => json({ error: "unavailable" }, 503), button: "Retry Invite", sameId: true },
    { outcome: "a definitive 422", first: () => json({ error: "invalid_param" }, 422), button: "Send In-Place Invite", sameId: false },
    { outcome: "a success", first: () => json(receipt), button: "Send In-Place Invite", sameId: false },
  ])("reuses the command id only when the outcome is unknown: $outcome", async ({ first, button, sameId }) => {
    let attempt = 0;
    const http = stubFetch({
      [`POST /portal/api/workrooms/${WORKROOM_ID}/relay-invite`]: () => ((attempt += 1) === 1 ? first() : json(receipt)),
    });
    await open();
    await userEvent.selectOptions(page.getByLabelText("Teammate to invite"), uuid(72));
    await page.getByRole("button", { name: "Send In-Place Invite" }).click();
    await page.getByRole("button", { name: button }).click();
    await expect.poll(() => http.calls.length).toBe(2);
    const [a, b] = http.calls.map((call) => (call.body as { client_command_id: string }).client_command_id);
    expect(a === b).toBe(sameId);
  });
});
