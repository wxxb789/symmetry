import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import type { BundleArtifact, MergeProposal } from "../lib/contract.ts";
import type { FleetPresenceStatus } from "../lib/fleet-presence.ts";
import { fleet, fleetInstance, type FleetInstance } from "../test-support/portal.ts";
import { uuid } from "../test-support/wire.ts";
import { InstancesFleetView } from "./instances-page.tsx";

const capabilities = (overrides: Partial<FleetInstance["harnesses"][number]["capabilities"]> = {}): FleetInstance["harnesses"][number]["capabilities"] => ({
  start: true,
  stream_events: true,
  cancel: true,
  steer_mode: "unsupported",
  resume: true,
  readonly_enforcement: "none",
  local_ccc_target: false,
  approval_bridge: false,
  usage_reporting: "unknown",
  ...overrides,
});
const cli = (kind: "codex" | "pi", installed: boolean): FleetInstance["harnesses"][number] => ({
  kind,
  installed,
  version_source: "unparsed",
  capabilities: capabilities({ readonly_enforcement: "os_sandbox" }),
  declared_capabilities: capabilities({ approval_bridge: true }),
  verified: { executable_resolved: installed, version_responded: installed, local_ccc_resolved: false },
  models: [],
  model_source: "failed",
  probed_at: "2026-12-10T10:00:00.000000Z",
  probe_timed_out: false,
  output_overflow: false,
});

const first = fleetInstance({ instance_id: uuid(401), hostname: "devbox", member_name: "Han", harnesses: [cli("codex", true), cli("pi", false)] });
const second = fleetInstance({ instance_id: uuid(402), hostname: "laptop", member_name: "Bob" });

const artifact = (id: string, approval_state: BundleArtifact["approval_state"]): BundleArtifact => ({
  id,
  kind: "mcp_server",
  scope: "team",
  target_path: `.mcp/${id}`,
  content_sha256: "a".repeat(64),
  executable: approval_state !== "not_required",
  approved: approval_state === "approved",
  approval_state,
});
const proposal: MergeProposal = {
  proposal_id: "prop-1",
  instance_id: first.instance_id,
  hostname: "devbox",
  owner_user_id: first.owner_user_id,
  artifact_id: "mixed",
  target_path: "config.toml",
  state: "pending",
  preview_sha256: "b".repeat(64),
  unified_diff: "--- a/config.toml\n+++ b/config.toml\n@@ -1 +1 @@\n-a = 1\n+a = 2\n",
  base_content_sha256: "c".repeat(64),
  created_at: null,
};

function mount(initial: { status?: FleetPresenceStatus; online?: ReadonlySet<string> | null } = {}) {
  const [status, setStatus] = createSignal<FleetPresenceStatus>(initial.status ?? "live");
  const [online, setOnline] = createSignal<ReadonlySet<string> | null>(initial.online ?? null);
  const onApprove = vi.fn();
  const onConsent = vi.fn();
  const data = fleet({
    instances: [first, second],
    pending_approvals: [artifact("needs-approval", "pending")],
    current_bundle: {
      revision_id: uuid(403),
      revision: 3,
      manifest_sha256: "d".repeat(64),
      git_commit_oid: "e".repeat(40),
      origin: "git",
      note: null,
      executable_change: false,
      approved_by_name: null,
      approved_at: null,
      inserted_at: null,
      artifacts: [artifact("notes-rule", "not_required")],
    },
    merge_proposals: [proposal],
  });
  render(() => (
    <InstancesFleetView
      data={data}
      loading={false}
      error={null}
      statusMessage={null}
      presenceStatus={status()}
      liveOnlineIds={online()}
      currentUserId={first.owner_user_id}
      onApproveArtifact={onApprove}
      onConsentProposal={onConsent}
    />
  ));
  return { onApprove, onConsent, setStatus, setOnline };
}

const row = (member: string) => page.getByRole("button", { name: new RegExp(`${member}.*Inspect diagnostics`) });
const summary = (): string => document.body.textContent.match(/\d+ online · \d+ disconnected/)?.[0] ?? "";

describe("presence", () => {
  it("lets live presence ids override the fleet read's online state and counts", async () => {
    const view = mount();
    expect(summary()).toBe("2 online · 0 disconnected");
    view.setOnline(new Set([second.instance_id]));
    flush();
    expect(summary()).toBe("1 online · 1 disconnected");
    await expect.element(row("Han")).toMatchTextContent("(disconnected)");
    await expect.element(row("Bob")).toMatchTextContent("(online)");
  });

  it("treats every instance as offline while the presence channel is disconnected", async () => {
    mount({ status: "disconnected", online: new Set([first.instance_id]) });
    expect(summary()).toBe("0 online · 2 disconnected");
    await expect.element(row("Han")).toMatchTextContent("(presence offline)");
    await expect.element(row("Bob")).toMatchTextContent("(presence offline)");
  });
});

it("shows effective, declared and missing capabilities, switching diagnostics from the keyboard", async () => {
  mount();
  (row("Han").element() as HTMLElement).focus();
  await userEvent.keyboard("{Enter}");
  const diagnostics = page.getByLabelText("Selected instance diagnostics");
  await expect.element(diagnostics).toMatchTextContent("CLI Capability Matrix · devbox");
  const cells = (name: string): string[] => [...diagnostics.getByRole("row").filter({ hasText: name }).element().children].map((cell) => cell.textContent);
  expect(cells("Codex")).toEqual(["Codex", "installed", "unsupported", "os_sandbox", "declared: yes", "no"]);
  expect(cells("Pi")[1]).toBe("not installed");
  await expect.element(page.getByRole("row").filter({ hasText: "notes-rule" })).toMatchTextContent("not required");

  (row("Bob").element() as HTMLElement).focus();
  await userEvent.keyboard("{Enter}");
  await expect.element(diagnostics).toMatchTextContent("CLI Capability Matrix · laptop");
});

it("approves the artifact for the selected instance and consents to the proposal, returning focus to its trigger", async () => {
  const view = mount();
  await page.getByRole("button", { name: "Confirm & Sync" }).click();
  expect(view.onApprove).toHaveBeenCalledExactlyOnceWith(first.instance_id, expect.objectContaining({ id: "needs-approval" }));

  await page.getByText("Mixed-Config Merge Proposals").click();
  const trigger = page.getByRole("button", { name: "Inspect Diff" });
  await trigger.click();
  await page.getByRole("button", { name: "Consent & Apply" }).click();
  expect(view.onConsent).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ proposal_id: "prop-1" }));
  await expect.poll(() => document.activeElement).toBe(trigger.element());
});
